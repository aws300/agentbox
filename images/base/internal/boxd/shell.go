package boxd

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

// shellReadLimit bounds one inbound WebSocket message.
const shellReadLimit = 1 << 20

// control is a text frame of the shell protocol.
type control struct {
	Type string `json:"type"`
	Cols uint32 `json:"cols"`
	Rows uint32 `json:"rows"`
}

// handleShell is GET /shell?cols=&rows=: an interactive login shell on a
// terminal, over WebSocket. Binary frames carry terminal bytes both ways; a
// text frame {"type":"resize","cols":N,"rows":N} resizes the terminal. The
// shell ends when the connection does, and the connection is closed when the
// shell exits.
func (d *Daemon) handleShell(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(NoTerminalHeader) != "" {
		fileError(w, http.StatusForbidden, "terminals are not allowed for this caller")

		return
	}

	q := r.URL.Query()
	cols, _ := strconv.ParseUint(q.Get("cols"), 10, 32)
	rows, _ := strconv.ParseUint(q.Get("rows"), 10, 32)

	// No Origin check: this listener is only reachable through the runtime's
	// session endpoint, which authenticates every handshake, and agentbox's
	// own proxy checks the browser's Origin before it connects here.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}

	defer func() { _ = conn.CloseNow() }()

	conn.SetReadLimit(shellReadLimit)

	cmd := exec.Command(d.shell, "-l") //nolint:gosec // the configured shell
	cmd.Dir = d.rootPath
	cmd.Env = append(d.environ(), "TERM=xterm-256color")

	var ptmx *os.File

	err = startChild(cmd, func() (serr error) {
		ptmx, serr = pty.StartWithSize(cmd, winsize(uint32(cols), uint32(rows)))

		return serr
	})
	if err != nil {
		d.logf("shell: %v", err)
		_ = conn.Close(websocket.StatusInternalError, "cannot start the shell")

		return
	}

	done := d.work()
	defer done()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
		_ = ptmx.Close()

		// Reap the shell; kill what ignores the hang-up.
		waited := make(chan struct{})

		go func() {
			_ = waitChild(cmd)

			close(waited)
		}()

		select {
		case <-waited:
		case <-time.After(2 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-waited
		}
	}()

	// Terminal to client.
	go func() {
		defer cancel()

		buf := make([]byte, outputChunk)

		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				werr := conn.Write(ctx, websocket.MessageBinary, buf[:n])
				if werr != nil {
					return
				}
			}

			if rerr != nil {
				_ = conn.Close(websocket.StatusNormalClosure, "the shell exited")

				return
			}
		}
	}()

	// Client to terminal.
	for {
		typ, data, rerr := conn.Read(ctx)
		if rerr != nil {
			return
		}

		if typ == websocket.MessageBinary {
			_, werr := ptmx.Write(data)
			if werr != nil {
				return
			}

			continue
		}

		var c control
		if json.Unmarshal(data, &c) == nil && c.Type == "resize" {
			_ = pty.Setsize(ptmx, winsize(c.Cols, c.Rows))
		}
	}
}
