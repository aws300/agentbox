package boxd

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// The interpreter of a box: POST /code runs a piece of code in a session
// that lasts as long as the box, so that what one call defines (variables,
// imports, functions) is there for the next. It is what Code Interpreter's
// executeCode is for a box of that kind.
//
//	POST /code {"language":"python","command":["python3"],"code":"…",
//	            "clearContext":false,"timeoutSeconds":300}
//	200 application/x-ndjson, one object per line:
//	    {"stdout":"<base64>"} {"stderr":"<base64>"} {"keepalive":true}
//	    {"exit":{"code":0,"error":"","restarted":false,"seconds":0.01}}   (last)
//	400 / 422 {"code":…,"message":"…"} before anything ran
//
// The session is one process: command, run as the user of boxd in the
// workspace root, with the driver code_kernel.py as its program (passed as
// an argument: no file is written anywhere). Cells run one at a time; a
// second request waits. clearContext, and a command other than the running
// session's, start a new process. A cell that runs longer than its timeout,
// or whose caller goes away, is interrupted (SIGINT, a KeyboardInterrupt in
// the cell); the session and its state stay. A session that does not come
// back within interruptGrace is killed, and so is one that ends by itself
// (os._exit, a crash, out of memory): the exit then says that the state is
// lost, and the next cell starts a new one.
//
// The session counts as work of the box only while a cell runs: an idle
// interpreter does not keep the session busy. It ends with the daemon
// (killAll) and with the flush of a mounted box, like every process of the
// box's user.

//go:embed code_kernel.py
var pythonKernel string

const (
	// CodeLanguagePython is the one language with a driver.
	CodeLanguagePython = "python"
	// codeMark is what the driver writes to both streams after a cell.
	codeMark = "\x00boxd-cell-end:"
	// interruptGrace is how long an interrupted cell may take to stop.
	interruptGrace = 3 * time.Second
	// defaultCodeTimeout and maxCodeTimeout bound one cell.
	defaultCodeTimeout = 300 * time.Second
	maxCodeTimeout     = 3600 * time.Second
	// maxCodeBytes is the largest cell.
	maxCodeBytes = 1 << 20
	// DefaultCodeOutputLimit is how much output of one cell is passed on;
	// the rest is dropped and the cell is told so on its standard error.
	DefaultCodeOutputLimit = 8 << 20
)

type codeRequest struct {
	Language       string   `json:"language"`
	Command        []string `json:"command"`
	Code           string   `json:"code"`
	ClearContext   bool     `json:"clearContext"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
}

type codeExit struct {
	Code  int    `json:"code"`
	Error string `json:"error,omitempty"`
	// Restarted says that the session ended with this cell: its state is
	// lost and the next cell starts a new one.
	Restarted bool    `json:"restarted,omitempty"`
	Seconds   float64 `json:"seconds"`
}

type codeEvent struct {
	Stdout    []byte    `json:"stdout,omitempty"`
	Stderr    []byte    `json:"stderr,omitempty"`
	KeepAlive bool      `json:"keepalive,omitempty"`
	Exit      *codeExit `json:"exit,omitempty"`
}

// codeChunk is output of the session: stream 1 or 2.
type codeChunk struct {
	stream int
	data   []byte
}

// codeCell is the cell a session is running: where its output goes.
type codeCell struct {
	data   chan codeChunk
	closed chan struct{}
}

// kernel is a running session.
type kernel struct {
	command []string
	cmd     *exec.Cmd
	control io.WriteCloser
	// dead is closed when the process has ended and its output was read.
	dead chan struct{}
	exit error

	mu   sync.Mutex
	cell *codeCell
}

// codeSessions are the sessions of a daemon, one per language, and the turn
// to run a cell.
type codeSessions struct {
	turn    chan struct{}
	mu      sync.Mutex
	kernels map[string]*kernel
}

func (d *Daemon) handleCode(w http.ResponseWriter, r *http.Request) {
	var req codeRequest

	err := json.NewDecoder(io.LimitReader(r.Body, maxCodeBytes*7)).Decode(&req)
	if err != nil {
		fileError(w, http.StatusBadRequest, "the request is not JSON")

		return
	}

	switch {
	case req.Language != CodeLanguagePython:
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"code": "language_not_supported", "message": "this box runs python only",
		})

		return
	case len(req.Command) == 0 || req.Command[0] == "":
		fileError(w, http.StatusBadRequest, "command is required")

		return
	case req.Code == "" || len(req.Code) > maxCodeBytes:
		fileError(w, http.StatusBadRequest, "code is required, at most 1 MiB")

		return
	}

	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = defaultCodeTimeout
	}

	timeout = min(timeout, maxCodeTimeout)

	// One cell at a time.
	select {
	case d.code.turn <- struct{}{}:
		defer func() { <-d.code.turn }()
	case <-r.Context().Done():
		return
	}

	begin := time.Now()

	k, err := d.kernelFor(req.Language, req.Command, req.ClearContext)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"code": "interpreter_not_available", "message": "the interpreter cannot be started: " + startError(err),
		})

		return
	}

	done := d.work()
	defer done()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	enc := json.NewEncoder(w)

	var sendMu sync.Mutex

	send := func(ev codeEvent) {
		sendMu.Lock()
		defer sendMu.Unlock()

		_ = enc.Encode(ev)
		_ = rc.Flush()
	}

	exit := d.runCell(r.Context(), k, req.Code, timeout, send)
	exit.Seconds = time.Since(begin).Seconds()

	if exit.Restarted {
		d.dropKernel(req.Language, k)
	}

	send(codeEvent{Exit: exit})
}

// kernelFor returns the running session of language, or starts one.
func (d *Daemon) kernelFor(language string, command []string, fresh bool) (*kernel, error) {
	d.code.mu.Lock()
	k := d.code.kernels[language]
	d.code.mu.Unlock()

	if k != nil {
		select {
		case <-k.dead:
			k = nil
		default:
		}
	}

	if k != nil && (fresh || !slices.Equal(k.command, command)) {
		d.dropKernel(language, k)

		k = nil
	}

	if k != nil {
		return k, nil
	}

	k, err := d.startKernel(command)
	if err != nil {
		return nil, err
	}

	d.code.mu.Lock()
	d.code.kernels[language] = k
	d.code.mu.Unlock()

	return k, nil
}

// dropKernel ends a session and forgets it.
func (d *Daemon) dropKernel(language string, k *kernel) {
	d.code.mu.Lock()
	if d.code.kernels[language] == k {
		delete(d.code.kernels, language)
	}
	d.code.mu.Unlock()

	k.kill()
	<-k.dead
}

func (k *kernel) kill() {
	_ = k.control.Close()

	if k.cmd.Process != nil {
		if syscall.Kill(-k.cmd.Process.Pid, syscall.SIGKILL) != nil {
			_ = k.cmd.Process.Kill()
		}
	}
}

func (d *Daemon) startKernel(command []string) (*kernel, error) {
	args := append(slices.Clone(command[1:]), "-u", "-c", pythonKernel)
	cmd := exec.Command(command[0], args...) //nolint:gosec // the interpreter the environment configures
	cmd.Dir = d.rootPath
	// A plot is a file, never a window.
	cmd.Env = append(d.environ(), "MPLBACKEND=Agg", "PYTHONUNBUFFERED=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var files []*os.File

	closeAll := func() {
		for _, f := range files {
			_ = f.Close()
		}
	}

	pipe := func() (*os.File, *os.File, error) {
		r, w, err := os.Pipe()
		if err == nil {
			files = append(files, r, w)
		}

		return r, w, err //nolint:wrapcheck // reported by the caller
	}

	outR, outW, err := pipe()
	if err != nil {
		return nil, err
	}

	errR, errW, err := pipe()
	if err != nil {
		closeAll()

		return nil, err
	}

	ctlR, ctlW, err := pipe()
	if err != nil {
		closeAll()

		return nil, err
	}

	cmd.Stdout, cmd.Stderr = outW, errW
	cmd.ExtraFiles = []*os.File{ctlR} // file descriptor 3

	err = startChild(cmd, cmd.Start)
	if err != nil {
		closeAll()

		return nil, err //nolint:wrapcheck // reported by the caller
	}

	_ = outW.Close()
	_ = errW.Close()
	_ = ctlR.Close()

	k := &kernel{command: slices.Clone(command), cmd: cmd, control: ctlW, dead: make(chan struct{})}

	var pumps sync.WaitGroup

	for stream, r := range map[int]*os.File{1: outR, 2: errR} {
		pumps.Go(func() { k.pump(stream, r) })
	}

	go func() {
		k.exit = waitChild(cmd)
		// What a child of the session left running may hold the pipes open.
		t := time.AfterFunc(drainGrace, func() {
			_ = outR.Close()
			_ = errR.Close()
		})

		pumps.Wait()
		t.Stop()
		close(k.dead)
	}()

	return k, nil
}

// pump passes the output of the session to the running cell. Between cells
// it is read and dropped, so that nothing blocks on a full pipe.
func (k *kernel) pump(stream int, r *os.File) {
	defer func() { _ = r.Close() }()

	buf := make([]byte, outputChunk)

	for {
		n, err := r.Read(buf)
		if n > 0 {
			k.mu.Lock()
			c := k.cell
			k.mu.Unlock()

			if c != nil {
				select {
				case c.data <- codeChunk{stream: stream, data: bytes.Clone(buf[:n])}:
				case <-c.closed:
				}
			}
		}

		if err != nil {
			return
		}
	}
}

// markScanner finds the end mark in one stream of a cell and passes on what
// comes before it.
type markScanner struct {
	mark []byte
	held []byte
	// tail is what followed the mark up to its closing NUL; done is set
	// once the mark was read whole.
	tail []byte
	done bool
}

// feed returns the output in data that is not part of the mark.
func (s *markScanner) feed(data []byte) []byte {
	if s.done {
		return nil
	}

	s.held = append(s.held, data...)

	if i := bytes.Index(s.held, s.mark); i >= 0 {
		rest := s.held[i+len(s.mark):]

		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			// The mark is here, its end is not yet.
			out := s.held[:i:i]
			s.held = s.held[i:]

			return out
		}

		s.tail, s.done = bytes.Clone(rest[:end]), true
		out := s.held[:i]
		s.held = nil

		return out
	}

	// Keep what may be the beginning of a mark.
	keep := 0

	for n := min(len(s.mark)-1, len(s.held)); n > 0; n-- {
		if bytes.HasPrefix(s.mark, s.held[len(s.held)-n:]) {
			keep = n

			break
		}
	}

	out := bytes.Clone(s.held[:len(s.held)-keep])
	s.held = bytes.Clone(s.held[len(s.held)-keep:])

	return out
}

// runCell runs one cell in k and reports how it ended.
func (d *Daemon) runCell(
	ctx context.Context, k *kernel, code string, timeout time.Duration, send func(codeEvent),
) *codeExit {
	var raw [12]byte

	_, _ = rand.Read(raw[:])
	nonce := hex.EncodeToString(raw[:])
	mark := []byte(codeMark + nonce + ":")

	cell := &codeCell{data: make(chan codeChunk, 16), closed: make(chan struct{})}

	k.mu.Lock()
	k.cell = cell
	k.mu.Unlock()

	defer func() {
		k.mu.Lock()
		k.cell = nil
		k.mu.Unlock()

		close(cell.closed)
	}()

	line, _ := json.Marshal(map[string]string{"nonce": nonce, "code": code})

	_, err := k.control.Write(append(line, '\n'))
	if err != nil {
		k.kill()
		<-k.dead

		return &codeExit{Code: -1, Error: "the interpreter had ended; run the code again", Restarted: true}
	}

	scan := map[int]*markScanner{1: {mark: mark}, 2: {mark: mark}}
	limit := d.codeOutputLimit
	passed := 0

	emit := func(c codeChunk) {
		out := scan[c.stream].feed(c.data)
		if len(out) == 0 || passed > limit {
			return
		}

		if passed += len(out); passed > limit {
			out = out[:len(out)-(passed-limit)]

			defer send(codeEvent{Stderr: fmt.Appendf(nil, "\n[output truncated after %d bytes]\n", limit)})
		}

		if c.stream == 1 {
			send(codeEvent{Stdout: out})
		} else {
			send(codeEvent{Stderr: out})
		}
	}

	finished := func() bool { return scan[1].done && scan[2].done }

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	keepAlive := time.NewTicker(keepAliveEvery)
	defer keepAlive.Stop()

	var (
		interrupted string
		giveUp      <-chan time.Time
	)

	interrupt := func(why string) {
		if interrupted != "" {
			return
		}

		interrupted = why
		_ = syscall.Kill(-k.cmd.Process.Pid, syscall.SIGINT)
		giveUp = time.After(interruptGrace)
	}

	done := ctx.Done()

	for !finished() {
		select {
		case c := <-cell.data:
			emit(c)
		case <-keepAlive.C:
			send(codeEvent{KeepAlive: true})
		case <-deadline.C:
			interrupt(fmt.Sprintf("timed out after %s", timeout))
		case <-done:
			done = nil

			interrupt("the caller went away")
		case <-giveUp:
			k.kill()
			<-k.dead

			return &codeExit{
				Code: -1, Restarted: true,
				Error: interrupted + "; the cell did not stop and the interpreter was restarted: its state is lost",
			}
		case <-k.dead:
			// It ended under the cell. Its last output is already here.
			for len(cell.data) > 0 {
				emit(<-cell.data)
			}

			exit := &codeExit{
				Code: exitStatus(k.exit), Restarted: true,
				Error: "the interpreter ended; its state is lost",
			}
			if interrupted != "" {
				exit.Error = interrupted + "; " + exit.Error
			}

			return exit
		}
	}

	status, _ := strconv.Atoi(string(scan[1].tail))
	exit := &codeExit{Code: status}

	if interrupted != "" {
		exit.Code = -1
		exit.Error = interrupted + "; the cell was interrupted, the interpreter and its state are kept"
	}

	return exit
}

// exitStatus is the exit code of an ended process, -1 when a signal ended it.
func exitStatus(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}

	if err != nil {
		return -1
	}

	return 0
}

// killCode ends every session.
func (d *Daemon) killCode() {
	d.code.mu.Lock()
	defer d.code.mu.Unlock()

	for _, k := range d.code.kernels {
		k.kill()
	}
}
