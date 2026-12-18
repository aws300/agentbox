package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// The workspace of a box is a directory of the box's own disk, unless the
// initialisation asks for a mount:
//
//	POST /invocations
//	{"action":"init","session":"<id>","workspace":{
//	   "type":"efs","fileSystem":"fs-…","accessPoint":"fsap-…","region":"…",
//	   "refreshKey":"<optional>",
//	   "credentials":{"accessKeyId":"…","secretAccessKey":"…","sessionToken":"…","expiration":"…"}}}
//
// boxd cannot mount: it is the box user. It passes the request to boxd-init,
// process 1 of the image, over a socket pair it was started with, and reports
// what boxd-init answers. boxd-init decides (internal/boxinit): the first
// initialisation of a box settles whether there is a workspace and which,
// and nothing later can change that. A box whose mount fails is not
// initialised: the answer is {"status":"error","code":"workspace_…"} with a
// code of initwire, never a box on the local directory. The caller must read
// the answer: "status" is "ready" and "workspace" is "mounted" when the mount
// was made. A daemon older than 0.6.0 ignores the workspace member and
// answers "ready" without a "workspace" member at all.
//
// Who can ask: the contract port is where AgentCore delivers
// InvokeAgentRuntime, which agentbox alone may call for the runtime. A
// process in the box can reach the port too, on the loopback address; it is
// too late for it, because the first initialisation has happened before any
// command of the box runs, and it does not have the box's refresh key.
//
// boxd does not look into the workspace member, never logs it, and
// overwrites every copy it made once the request is answered. Started by
// boxd-init it also makes itself undumpable (Harden), so that a process of
// the box user cannot read its memory or use its end of the socket.

// maxInvocation bounds the body of /invocations.
const maxInvocation = 64 << 10

// actionRefresh is the action of /invocations that replaces the credentials
// of the mounted workspace. It needs the refresh key the initialisation
// carried.
const actionRefresh = "workspace-refresh"

// InitClient sends one request to boxd-init and returns its reply.
type InitClient interface {
	Do(ctx context.Context, request []byte) (*initwire.Reply, error)
}

// workspace passes the initialisation on to boxd-init and returns the state
// of the workspace (initwire.StateLocal or StateMounted).
func (d *Daemon) workspace(ctx context.Context, action, session string, ws json.RawMessage) (string, *initwire.Error) {
	wanted := len(ws) > 0 && string(ws) != "null"

	if d.init == nil {
		if wanted {
			return "", initwire.Errorf(initwire.CodeUnsupported, "this box was started without boxd-init")
		}

		return initwire.StateLocal, nil
	}

	op := initwire.OpInit

	switch {
	case action == actionRefresh:
		op = initwire.OpRefresh
	case !wanted && session == "":
		// An initialisation that names nothing still settles the box: it
		// has no workspace.
		session = "-"
	}

	if wanted && session == "" {
		return "", initwire.Errorf(initwire.CodeInvalid, "session")
	}

	// Assembled by hand: the workspace is passed on as it came, undecoded.
	sess, _ := json.Marshal(session)
	req := make([]byte, 0, len(ws)+len(sess)+64)
	req = append(req, `{"op":"`+op+`","session":`...)
	req = append(req, sess...)

	if wanted {
		req = append(req, `,"workspace":`...)
		req = append(req, ws...)
	}

	req = append(req, '}')
	defer initwire.Wipe(req)

	d.initMu.Lock()
	defer d.initMu.Unlock()

	reply, err := d.init.Do(ctx, req)
	if err != nil {
		d.logf("init: boxd-init: %v", err)

		return "", initwire.Errorf(initwire.CodeMountFailed, "boxd-init did not answer")
	}

	if !reply.OK {
		return "", &initwire.Error{Code: reply.Code, Message: reply.Message}
	}

	if reply.MountMillis > 0 {
		// The directory boxd opened at its start is now under the mount.
		err = d.remount()
		if err != nil {
			d.logf("init: %v", err)

			return "", initwire.Errorf(initwire.CodeMountFailed, "the mounted workspace cannot be opened")
		}

		d.logf("init: workspace mounted in %d ms", reply.MountMillis)
	}

	return reply.Workspace, nil
}

// remount opens the workspace root again, after something was mounted over
// it. Nothing of the box runs yet, so nobody holds the old one.
func (d *Daemon) remount() error {
	root, err := os.OpenRoot(d.rootPath)
	if err != nil {
		return fmt.Errorf("workspace root: %w", err)
	}

	if old := d.root.Swap(root); old != nil {
		_ = old.Close()
	}

	return nil
}

// warmupMount has boxd-init run the mount helper's programs once (the
// build warmup hook).
func (d *Daemon) warmupMount() {
	if d.init == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	d.initMu.Lock()
	defer d.initMu.Unlock()

	_, err := d.init.Do(ctx, []byte(`{"op":"`+initwire.OpWarmup+`"}`))
	if err != nil {
		d.logf("warmup: boxd-init: %v", err)
	}
}

// socketClient is the InitClient on the socket pair boxd-init made.
type socketClient struct {
	mu   sync.Mutex
	conn net.Conn
}

// mountWait is how long boxd waits for boxd-init: a little longer than
// boxd-init gives a mount.
const mountWait = 60 * time.Second

func (c *socketClient) Do(ctx context.Context, request []byte) (*initwire.Reply, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// The caller's deadline when it has one (a flush may take minutes),
	// and never longer than the longest request there is.
	deadline := time.Now().Add(mountWait)
	if dl, ok := ctx.Deadline(); ok {
		deadline = dl
		if limit := time.Now().Add(flushWaitMax); dl.After(limit) {
			deadline = limit
		}
	}

	_ = c.conn.SetDeadline(deadline)

	_, err := c.conn.Write(request)
	if err != nil {
		return nil, fmt.Errorf("send: %w", err)
	}

	buf := make([]byte, initwire.MaxMessage)

	n, err := c.conn.Read(buf)
	if err != nil {
		return nil, fmt.Errorf("receive: %w", err)
	}

	var reply initwire.Reply

	err = json.Unmarshal(buf[:n], &reply)
	if err != nil {
		return nil, fmt.Errorf("reply: %w", err)
	}

	return &reply, nil
}

// InitFromEnv returns the connection to boxd-init when this process was
// started by it (initwire.FDEnv names the descriptor), and nil otherwise.
// The descriptor is closed for every process boxd starts, and the variable
// is removed from the environment they get.
func InitFromEnv() (InitClient, error) {
	v := os.Getenv(initwire.FDEnv)
	if v == "" {
		return nil, nil //nolint:nilnil // no boxd-init is not an error
	}

	_ = os.Unsetenv(initwire.FDEnv)

	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, errors.New("boxd-init descriptor: not a descriptor number")
	}

	syscall.CloseOnExec(fd)

	f := os.NewFile(uintptr(fd), "boxd-init")
	defer func() { _ = f.Close() }()

	conn, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("boxd-init descriptor: %w", err)
	}

	return &socketClient{conn: conn}, nil
}

// prctl(2) options that package syscall does not name.
const (
	prSetDumpable       = 4
	prSetChildSubreaper = 36
)

// Harden makes this process undumpable: another process of the same user
// can then neither attach to it nor read its memory or its descriptors
// through /proc. boxd calls it when it holds the socket to boxd-init, over
// which the credentials of a workspace pass.
func Harden() error {
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0)
	if errno != 0 {
		return fmt.Errorf("undumpable: %w", errno)
	}

	return nil
}

// AdoptOrphans makes this process the one that inherits the orphans among
// its descendants, as process 1 does for the whole container. boxd calls it
// when it is not process 1 (boxd-init is), so that the reaper keeps
// collecting what the box's commands leave behind.
func AdoptOrphans() error {
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0)
	if errno != 0 {
		return fmt.Errorf("subreaper: %w", errno)
	}

	return nil
}
