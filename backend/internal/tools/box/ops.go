package box

import (
	"context"
	"errors"
	"io"
	"net/http"
	pathpkg "path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

// touchEvery is how often a long call or an open connection refreshes the
// box's activity, so that a box in use is never stopped as idle.
const touchEvery = time.Minute

// target is a box opened for one operation: authorized, alive and with the
// caller's AWS session.
type target struct {
	p    *core.Principal
	be   Backend
	caps Capabilities
	sess Session
}

// open loads the caller's box and checks everything an operation needs
// before any downstream call: ownership, authorization against the
// environment in the record, state, absolute expiry and idle timeout.
func (s *Service) open(ctx context.Context, boxID string, action core.Action) (*target, error) {
	p, rec, err := s.admit(ctx, boxID, action)
	if err != nil {
		return nil, err
	}

	env, be, ok := s.environment(rec.Environment)
	if !ok || be == nil {
		return nil, core.Unsupported("the environment of this box is no longer available")
	}

	err = s.store.Touch(ctx, p.OwnerKey, core.RecordBox, rec.ID, s.now())
	if err != nil {
		return nil, storeErr(err)
	}

	awsCfg, err := s.aws.Config(ctx, p)
	if err != nil {
		return nil, asCoreError(err)
	}

	return &target{
		p:    p,
		be:   be,
		caps: be.Capabilities(env),
		sess: Session{AWS: awsCfg, Env: env, Record: rec, Principal: p},
	}, nil
}

// admit is the part of open that needs nothing downstream: the caller's box,
// authorized for action, ready and not over.
func (s *Service) admit(ctx context.Context, boxID string, action core.Action) (*core.Principal, *core.Record, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, nil, err
	}

	rec, err := s.load(ctx, p, boxID)
	if err != nil {
		return nil, nil, err
	}

	err = s.authz.Check(ctx, p, action, core.Environment(rec.Environment, rec.ID))
	if err != nil {
		return nil, nil, err
	}

	switch rec.State {
	case core.StateReady:
	case core.StateCreating:
		return nil, nil, core.Unavailable("the box is still being created", time.Second, nil)
	case core.StateStopping, core.StateStopped:
		return nil, nil, ended()
	default:
		return nil, nil, ended()
	}

	if reason := over(rec, s.now()); reason != "" {
		// Close it now rather than waiting for the reaper; the caller is
		// told either way.
		_, serr := s.shutdown(ctx, rec, p, "", reason)
		if serr != nil {
			s.log.WarnContext(ctx, "box: stop expired box", "box_id", rec.ID, "error", serr)
		}

		return nil, nil, ended()
	}

	return p, rec, nil
}

// SetIdleTimeout implements API.
func (s *Service) SetIdleTimeout(ctx context.Context, boxID string, d time.Duration) (*Box, error) {
	if d <= 0 {
		return nil, core.Invalid("idle_timeout must be positive")
	}

	p, rec, err := s.admit(ctx, boxID, core.ActionBoxExec)
	if err != nil {
		return nil, err
	}

	env, _, ok := s.environment(rec.Environment)
	if !ok {
		return nil, core.Unsupported("the environment of this box is no longer available")
	}

	idle := effectiveIdle(env, d, env.MaxSessionTTL.Or(defaultSessionTTL))

	for i := 0; ; i++ {
		rec.IdleTimeout = idle
		if mounted(rec) {
			// Never past the runtime's own idle limit (workspace.go).
			rec.IdleTimeout = min(idle, env.Workspace.MaxIdle())
		}

		// The limit counts from now.
		rec.LastActive = s.now()

		err = s.store.Update(ctx, rec)
		if err == nil {
			break
		}

		if !core.IsCode(err, core.CodeConflict) || i >= 3 {
			err = storeErr(err)

			break
		}

		// Somebody else changed the record: only a box that is still
		// running gets a new limit.
		p, rec, err = s.admit(ctx, boxID, core.ActionBoxExec)
		if err != nil {
			return nil, err
		}
	}

	s.auditStep(ctx, p, rec, core.ActionBoxExec, "set_idle_timeout", nil, err)

	if err != nil {
		return nil, err
	}

	return s.view(rec), nil
}

// DaemonAction maps a request path of the in-box daemon to the action it
// needs. ok is false for everything the daemon serves that no caller of
// API.Daemon may reach: the interactive shell (box:shell has its own
// entrance), the initialisation (agentbox's own step of a creation) and
// anything else. An empty action is a path any holder of a daemon target may
// request: the health check.
func DaemonAction(path string) (action core.Action, ok bool) {
	// Only a path in its canonical form: the daemon's router must see
	// exactly what was matched here.
	if path != pathpkg.Clean(path) {
		return "", false
	}

	switch {
	case path == "/health":
		return "", true
	case path == "/files":
		return core.ActionBoxFiles, true
	case strings.HasPrefix(path, "/filesystem.Filesystem/"):
		return core.ActionBoxFiles, true
	case strings.HasPrefix(path, "/process.Process/"):
		return core.ActionBoxExec, true
	}

	return "", false
}

// Daemon implements API.
func (s *Service) Daemon(ctx context.Context, boxID string, action core.Action) (*PortTarget, error) {
	if action != core.ActionBoxExec && action != core.ActionBoxFiles {
		return nil, core.Internal(errors.New("box: a daemon target is for box:exec or box:files"))
	}

	t, err := s.open(ctx, boxID, action)
	if err != nil {
		return nil, err
	}

	db, ok := t.be.(DaemonBackend)
	if !ok {
		return nil, core.Unsupported("environment %q has no box daemon", t.sess.Env.Name)
	}

	// A terminal is the interactive shell by another name.
	opts := DaemonOptions{
		NoTerminal: !t.caps.Shell ||
			!s.authz.Allowed(ctx, t.p, core.ActionBoxShell, core.Environment(t.sess.Record.Environment, t.sess.Record.ID)),
	}

	var pt *PortTarget

	err = s.callOpen(ctx, t, action, "daemon", func(ctx context.Context) error {
		var derr error

		pt, derr = db.Daemon(ctx, t.sess, opts)

		return derr
	})
	if err != nil {
		return nil, err
	}

	return &PortTarget{
		BaseURL: pt.BaseURL,
		Transport: &daemonTransport{
			next:   pt.Transport,
			action: action,
			mark:   s.marker(t.sess.Record),
			gone: func(ctx context.Context) {
				_, serr := s.shutdown(context.WithoutCancel(ctx), t.sess.Record, t.p, "", "session_gone")
				if serr != nil {
					s.log.WarnContext(ctx, "box: record ended session", "box_id", t.sess.Record.ID, "error", serr)
				}
			},
		},
	}, nil
}

// daemonTransport carries the requests of one action to the daemon of a box
// and nothing else, reports them as activity, and records a box whose
// session has ended as stopped.
type daemonTransport struct {
	next   http.RoundTripper
	action core.Action
	mark   func()
	gone   func(ctx context.Context)
}

func (t *daemonTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	action, ok := DaemonAction(r.URL.Path)
	if !ok || (action != "" && action != t.action) {
		return nil, core.NotFound("daemon operation")
	}

	t.mark()

	resp, err := t.next.RoundTrip(r)
	if errors.Is(err, ErrSessionGone) {
		t.gone(r.Context())

		return nil, ended()
	}

	// The output of a process is streamed for as long as it runs.
	withActivity(resp, t.mark)

	return resp, err //nolint:wrapcheck // a transparent wrapper
}

// call runs one downstream step for an opened box: it keeps the box active
// while the step runs, audits it, and translates its error.
func (s *Service) call(
	ctx context.Context, t *target, action core.Action, step string, fn func(context.Context) error,
) error {
	stop := s.keepActive(ctx, t.sess.Record)
	tctx, trace := WithCallTrace(ctx)
	err := fn(tctx)

	stop()
	s.auditStep(ctx, t.p, t.sess.Record, action, step, trace, err)

	if err == nil {
		return nil
	}

	if errors.Is(err, ErrSessionGone) {
		// The session ended downstream (its own timeout, or stopped out of
		// band). The box is over; it is never replaced behind the caller.
		_, serr := s.shutdown(ctx, t.sess.Record, t.p, "", "session_gone")
		if serr != nil {
			s.log.WarnContext(ctx, "box: record ended session", "box_id", t.sess.Record.ID, "error", serr)
		}

		return ended()
	}

	return asCoreError(err)
}

// keepActive touches the record now and then until the returned function is
// called, and once more at the end.
func (s *Service) keepActive(ctx context.Context, rec *core.Record) (stop func()) {
	done := make(chan struct{})

	var wg sync.WaitGroup

	wg.Go(func() {
		tick := time.NewTicker(touchInterval(rec.IdleTimeout))
		defer tick.Stop()

		for {
			select {
			case <-done:
				return
			case <-tick.C:
				s.touch(ctx, rec)
			}
		}
	})

	return func() {
		close(done)
		wg.Wait()
		s.touch(ctx, rec)
	}
}

func touchInterval(idle time.Duration) time.Duration {
	if idle > 0 && idle/3 < touchEvery {
		return max(idle/3, time.Second)
	}

	return touchEvery
}

func (s *Service) touch(ctx context.Context, rec *core.Record) {
	// Best effort, and still wanted when the caller has gone away.
	_ = s.store.Touch(context.WithoutCancel(ctx), rec.OwnerKey, core.RecordBox, rec.ID, s.now())
}

// ExecuteCode implements API.
func (s *Service) ExecuteCode(ctx context.Context, boxID string, req CodeRequest, emit func(Event)) error {
	t, err := s.open(ctx, boxID, core.ActionBoxExec)
	if err != nil {
		return err
	}

	if !t.caps.ExecuteCode {
		return core.Unsupported("environment %q does not run code; use a command", t.sess.Env.Name)
	}

	switch req.Language {
	case LangPython, LangJavaScript, LangTypeScript:
	default:
		return core.Invalid("language must be python, javascript or typescript")
	}

	if strings.TrimSpace(req.Code) == "" {
		return core.Invalid("code is required")
	}

	// An execution is sent once. Whatever its error, it is not replayed.
	return s.call(ctx, t, core.ActionBoxExec, "execute_code", func(ctx context.Context) error {
		return t.be.ExecuteCode(ctx, t.sess, req, emit)
	})
}

// ExecuteCommand implements API.
func (s *Service) ExecuteCommand(ctx context.Context, boxID string, req CommandRequest, emit func(Event)) error {
	t, err := s.open(ctx, boxID, core.ActionBoxExec)
	if err != nil {
		return err
	}

	if !t.caps.ExecuteCommand {
		return core.Unsupported("environment %q does not run commands", t.sess.Env.Name)
	}

	if strings.TrimSpace(req.Command) == "" {
		return core.Invalid("command is required")
	}

	if req.Timeout < 0 {
		return core.Invalid("timeout must not be negative")
	}

	if req.Input == nil {
		return s.call(ctx, t, core.ActionBoxExec, "execute_command", func(ctx context.Context) error {
			return t.be.ExecuteCommand(ctx, t.sess, req, emit)
		})
	}

	if !t.caps.Stdin {
		return stdinNotSupported(t.sess.Env.Name)
	}

	// A command that waits for input does not end by itself when the box is
	// stopped under it: the call is cancelled then, and says why.
	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	w := s.watchEnd(t.sess.Record, func() { cancel(errBoxEnded) })
	err = s.call(wctx, t, core.ActionBoxExec, "execute_command_stream", func(ctx context.Context) error {
		return t.be.ExecuteCommand(ctx, t.sess, req, emit)
	})

	if w.stop() {
		return boxEnded()
	}

	return err
}

// openFiles opens a box for a file operation.
func (s *Service) openFiles(ctx context.Context, boxID string) (*target, error) {
	t, err := s.open(ctx, boxID, core.ActionBoxFiles)
	if err != nil {
		return nil, err
	}

	if !t.caps.Files {
		return nil, core.Unsupported("environment %q has no file operations", t.sess.Env.Name)
	}

	return t, nil
}

func checkPaths(paths []string) error {
	if len(paths) == 0 {
		return core.Invalid("paths is required")
	}

	if slices.ContainsFunc(paths, func(p string) bool { return strings.TrimSpace(p) == "" }) {
		return core.Invalid("a path must not be empty")
	}

	return nil
}

// WriteFiles implements API.
func (s *Service) WriteFiles(ctx context.Context, boxID string, files []File) error {
	t, err := s.openFiles(ctx, boxID)
	if err != nil {
		return err
	}

	if len(files) == 0 {
		return core.Invalid("files is required")
	}

	for _, f := range files {
		if strings.TrimSpace(f.Path) == "" {
			return core.Invalid("every file needs a path")
		}

		if f.Binary && !t.caps.BinaryFiles {
			return core.Unsupported("environment %q stores text files only", t.sess.Env.Name)
		}
	}

	return s.call(ctx, t, core.ActionBoxFiles, "write_files", func(ctx context.Context) error {
		return t.be.WriteFiles(ctx, t.sess, files)
	})
}

// ReadFiles implements API.
func (s *Service) ReadFiles(ctx context.Context, boxID string, paths []string) ([]File, error) {
	t, err := s.openFiles(ctx, boxID)
	if err != nil {
		return nil, err
	}

	err = checkPaths(paths)
	if err != nil {
		return nil, err
	}

	var out []File

	err = s.call(ctx, t, core.ActionBoxFiles, "read_files", func(ctx context.Context) error {
		var rerr error

		out, rerr = t.be.ReadFiles(ctx, t.sess, paths)

		return rerr
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// ListFiles implements API.
func (s *Service) ListFiles(ctx context.Context, boxID, path string) ([]FileInfo, error) {
	t, err := s.openFiles(ctx, boxID)
	if err != nil {
		return nil, err
	}

	var out []FileInfo

	err = s.call(ctx, t, core.ActionBoxFiles, "list_files", func(ctx context.Context) error {
		var lerr error

		out, lerr = t.be.ListFiles(ctx, t.sess, path)

		return lerr
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// RemoveFiles implements API.
func (s *Service) RemoveFiles(ctx context.Context, boxID string, paths []string) error {
	t, err := s.openFiles(ctx, boxID)
	if err != nil {
		return err
	}

	err = checkPaths(paths)
	if err != nil {
		return err
	}

	return s.call(ctx, t, core.ActionBoxFiles, "remove_files", func(ctx context.Context) error {
		return t.be.RemoveFiles(ctx, t.sess, paths)
	})
}

// Shell implements API.
func (s *Service) Shell(ctx context.Context, boxID string, size TermSize) (ShellConn, error) {
	t, err := s.open(ctx, boxID, core.ActionBoxShell)
	if err != nil {
		return nil, err
	}

	sb, ok := t.be.(ShellBackend)
	if !ok || !t.caps.Shell {
		return nil, core.Unsupported("environment %q has no interactive shell", t.sess.Env.Name)
	}

	var conn ShellConn

	err = s.callOpen(ctx, t, core.ActionBoxShell, "shell", func(ctx context.Context) error {
		var serr error

		conn, serr = sb.Shell(ctx, t.sess, size)

		return serr
	})
	if err != nil {
		return nil, err
	}

	sh := &activeShell{ShellConn: conn, mark: s.marker(t.sess.Record)}
	// An open shell is use of the box, also while nothing is typed or
	// printed: somebody is attached to it. The box is not stopped as idle
	// under an open terminal; its idle time starts when the shell is closed,
	// which is at the latest when the stream reaches its maximum age.
	sh.attached = s.keepActive(context.WithoutCancel(ctx), t.sess.Record)
	// Closing the connection is what ends a read on it.
	sh.watch = s.watchEnd(t.sess.Record, func() { _ = conn.Close() })

	return sh, nil
}

// errBoxEnded is the cause of a stream that was ended because its box was.
var errBoxEnded = errors.New("box: the box ended under an open stream")

// boxEnded is what an open stream (a shell, a command with standard input)
// ends with when its box is stopped: the reason word box_ended.
func boxEnded() *core.Error {
	return core.Unsupported("box_ended: the box was stopped while the stream was open")
}

// endWatchEvery is how often an open stream looks whether its box is still
// ready. The box may be stopped through any replica.
const endWatchEvery = 2 * time.Second

// endWatch ends an open stream when its box is no longer ready.
type endWatch struct {
	s    *Service
	rec  *core.Record
	done chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

// watchEnd calls end, once, when the box of rec is found stopping, stopped
// or gone. A box that is being stopped stops the processes of its user, and
// a stream of one of them would otherwise end as if the process had ended by
// itself, or not at all.
func (s *Service) watchEnd(rec *core.Record, end func()) *endWatch {
	w := &endWatch{s: s, rec: rec, done: make(chan struct{})}

	w.wg.Go(func() {
		tick := time.NewTicker(s.endWatchEvery)
		defer tick.Stop()

		for {
			select {
			case <-w.done:
				return
			case <-tick.C:
			}

			if w.ended() {
				end()

				return
			}
		}
	})

	return w
}

// ended reports whether the box is no longer ready, as the store has it now.
// A store that does not answer says nothing.
func (w *endWatch) ended() bool {
	ctx, cancel := context.WithTimeout(w.s.bg, endWatchEvery)
	defer cancel()

	rec, err := w.s.store.Get(ctx, w.rec.OwnerKey, core.RecordBox, w.rec.ID)
	if err != nil {
		return core.IsCode(err, core.CodeNotFound)
	}

	return rec.State != core.StateReady
}

// stop ends the watch and reports whether the box has ended: asked once more
// now, so that a stream the stop itself ended says so whichever came first.
func (w *endWatch) stop() bool {
	w.once.Do(func() { close(w.done) })
	w.wg.Wait()

	return w.ended()
}

// Port implements API.
func (s *Service) Port(ctx context.Context, boxID string, port int) (*PortTarget, error) {
	t, err := s.open(ctx, boxID, core.ActionBoxPort)
	if err != nil {
		return nil, err
	}

	// Only the ports the environment declares exist for a caller.
	if !slices.Contains(t.caps.Ports, port) {
		return nil, core.NotFound("port")
	}

	pb, ok := t.be.(PortBackend)
	if !ok {
		return nil, core.Unsupported("environment %q exposes no ports", t.sess.Env.Name)
	}

	var pt *PortTarget

	err = s.callOpen(ctx, t, core.ActionBoxPort, "port", func(ctx context.Context) error {
		var perr error

		pt, perr = pb.Port(ctx, t.sess, port)

		return perr
	})
	if err != nil {
		return nil, err
	}

	if pt.Transport == nil {
		return pt, nil
	}

	return &PortTarget{
		BaseURL:   pt.BaseURL,
		Transport: &activeTransport{next: pt.Transport, mark: s.marker(t.sess.Record)},
	}, nil
}

// callOpen is call for a step that returns a long-lived connection: the
// connection itself reports activity afterwards.
func (s *Service) callOpen(
	ctx context.Context, t *target, action core.Action, step string, fn func(context.Context) error,
) error {
	tctx, trace := WithCallTrace(ctx)
	err := fn(tctx)
	s.auditStep(ctx, t.p, t.sess.Record, action, step, trace, err)

	if errors.Is(err, ErrSessionGone) {
		_, serr := s.shutdown(ctx, t.sess.Record, t.p, "", "session_gone")
		if serr != nil {
			s.log.WarnContext(ctx, "box: record ended session", "box_id", t.sess.Record.ID, "error", serr)
		}

		return ended()
	}

	return asCoreError(err)
}

// marker returns a function that records activity on the box, at most once
// per touch interval.
func (s *Service) marker(rec *core.Record) func() {
	var (
		mu   sync.Mutex
		last = time.Now()
	)

	every := touchInterval(rec.IdleTimeout)
	owner, id := rec.OwnerKey, rec.ID

	return func() {
		mu.Lock()

		due := time.Since(last) >= every
		if due {
			last = time.Now()
		}

		mu.Unlock()

		if due {
			_ = s.store.Touch(context.Background(), owner, core.RecordBox, id, s.now())
		}
	}
}

// activeShell reports terminal traffic as activity of the box.
type activeShell struct {
	ShellConn

	mark  func()
	watch *endWatch
	// attached ends the activity an open shell counts as.
	attached func()
	closed   sync.Once
}

// Read returns what the shell prints. When the shell ends because its box
// was stopped, the error is boxEnded and not the end of the shell.
func (c *activeShell) Read(p []byte) (int, error) {
	n, err := c.ShellConn.Read(p)
	if n > 0 {
		c.mark()
	}

	if err != nil && n == 0 && c.watch.stop() {
		return 0, boxEnded()
	}

	return n, err //nolint:wrapcheck // a transparent wrapper: io.EOF must stay io.EOF
}

// Close ends the shell and the watch on its box.
func (c *activeShell) Close() error {
	c.watch.once.Do(func() { close(c.watch.done) })
	c.closed.Do(c.attached)

	return c.ShellConn.Close() //nolint:wrapcheck // a transparent wrapper
}

func (c *activeShell) Write(p []byte) (int, error) {
	c.mark()

	return c.ShellConn.Write(p) //nolint:wrapcheck // a transparent wrapper
}

// activeTransport reports requests to a port as activity of the box.
type activeTransport struct {
	next http.RoundTripper
	mark func()
}

func (t *activeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mark()

	resp, err := t.next.RoundTrip(r)
	withActivity(resp, t.mark)

	return resp, err //nolint:wrapcheck // a transparent wrapper
}

// withActivity makes the body of resp report activity of the box while it
// is in use, so that a box is not stopped as idle in the middle of a
// download or of a stream it is serving:
//
//   - An ordinary response counts while its body is being read: the caller
//     asked for it and is still taking it.
//   - An upgraded connection (a WebSocket to a port) counts when the client
//     writes. What the box sends on its own does not: a page left open in a
//     tab, whose server keeps pushing, must not keep the box for ever.
//
// A request counts when it is made, in the transports above. A connection
// that is open and silent is not activity.
func withActivity(resp *http.Response, mark func()) {
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		return
	}

	if rwc, ok := resp.Body.(io.ReadWriteCloser); ok {
		resp.Body = &activeStream{ReadWriteCloser: rwc, mark: mark}

		return
	}

	resp.Body = &activeBody{ReadCloser: resp.Body, mark: mark}
}

// activeBody reports the reading of a response body as activity.
type activeBody struct {
	io.ReadCloser

	mark func()
}

func (b *activeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.mark()
	}

	return n, err //nolint:wrapcheck // a transparent wrapper: io.EOF must stay io.EOF
}

// activeStream reports what the client writes on an upgraded connection as
// activity.
type activeStream struct {
	io.ReadWriteCloser

	mark func()
}

func (s *activeStream) Write(p []byte) (int, error) {
	s.mark()

	return s.ReadWriteCloser.Write(p) //nolint:wrapcheck // a transparent wrapper
}
