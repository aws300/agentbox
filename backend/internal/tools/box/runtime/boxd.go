package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/config"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// This file is the "boxd" daemon mode: the daemon of images/base, reached
// over the runtime's session endpoint. The daemon speaks the Connect protocol
// with JSON for the envd process and filesystem services, plain HTTP for
// /files and WebSocket for /shell.
//
// Measured on 2026-12-16 (us-west-2): a Connect server stream, a WebSocket and
// server-sent events pass through the session endpoint as they are produced;
// a 128 MiB request body, 16 concurrent streams and a stream of 150 s passed.
//
// UNVERIFIED (architecture §12 item 16): the limits themselves. AWS's sample
// reports that a streaming connection is ended after 60 minutes, which is also
// the longest command allowed here.

// initPayload is the body of the initialisation call. It names the session
// to the daemon, which from then on refuses a request sent to another one
// (sessionHeader).
func initPayload(t target) []byte {
	raw, _ := json.Marshal(map[string]string{"action": "init", "session": t.sessionID})

	return raw
}

// A request to the daemon names the runtime session it is meant for. AgentCore
// starts a new, empty session under the address of one that has ended (measured
// on 2026-12-16: a request to the session endpoint of a session reaped as idle
// is answered by a fresh session, not by 404 SessionNotFound). The daemon of
// that session was never initialised and answers 410 with the error header,
// which is how the box is found to be gone. An image whose daemon does not
// know the header (boxd before 0.2.0) cannot tell.
const (
	sessionHeader     = "X-Boxd-Session"
	daemonErrorHeader = "X-Boxd-Error"
	sessionMismatch   = "session-mismatch"
	// workspaceFlushed is the answer of a box whose workspace has been
	// flushed (boxd 0.7.0): it takes no more work and is about to be
	// stopped.
	workspaceFlushed = "workspace-flushed"
	// noTerminalHeader forbids the request to start anything on a terminal
	// (boxd 0.3.0 and later; an older daemon ignores it).
	noTerminalHeader = "X-Boxd-No-Terminal"
	// detachHeader gives a process started by the request envd's lifetime:
	// it runs on when the caller disconnects and ends at the request's
	// deadline, by a signal or with the box (boxd 0.4.0 and later; an older
	// daemon ignores it and ends the process with the call). Only a daemon
	// target carries it, so only the E2B entrance, whose SDKs start a
	// background command and disconnect from it. agentbox's own commands
	// still end with their call.
	detachHeader = "X-Boxd-Detach"
	// daemonHeaderPrefix is the prefix of the headers that steer the daemon.
	// Only agentbox sets them: a caller's are dropped.
	daemonHeaderPrefix = "X-Boxd-"
)

// maxEnvelope bounds one message of a Connect stream.
const maxEnvelope = 8 << 20

// daemon is a client of the daemon in one box.
type daemon struct {
	base *url.URL
	hc   *http.Client
	// session is the runtime session id, sent with every request to the
	// daemon; empty for a port of an application.
	session string
}

// startBoxd creates the session by running the image's initialisation,
// records the session endpoint AWS returns, and waits for the daemon.
func (b *Backend) startBoxd(ctx context.Context, s box.Session, t target) error {
	ac, err := b.agentCore(ctx, s, b)
	if err != nil {
		return err
	}

	payload, err := startPayload(s, t)
	if err != nil {
		return err
	}

	endpoint, answer, err := ac.invoke(ctx, t, payload)
	wipe(payload)

	if err != nil {
		return awsErr(err, "initialise the session")
	}

	if s.Workspace != nil {
		// Before anything else: a box that was asked to mount and did not
		// is not a box. It is ended here, so that this is a creation that
		// created nothing.
		if code := mountAnswer(answer); code != "" {
			serr := b.Stop(ctx, s)

			return &box.MountError{Code: code, Stopped: serr == nil}
		}
	}

	if endpoint == "" {
		// The session exists but can never be reached. End it, so that
		// this is a creation that created nothing.
		_ = b.Stop(ctx, s)

		return core.Unsupported(
			"environment %q returned no session endpoint: its runtime needs allowedPorts for the boxd daemon", s.Env.Name)
	}

	if _, err = b.portBase(endpoint, daemonPortOf(s.Env)); err != nil {
		_ = b.Stop(ctx, s)

		return err
	}

	if s.Record.Downstream == nil {
		s.Record.Downstream = map[string]string{}
	}

	s.Record.Downstream[keyEndpoint] = endpoint

	d, err := b.daemon(ctx, s)
	if err != nil {
		return err
	}

	// The proxy answers 424 or 502 until the daemon listens.
	deadline := b.now().Add(b.readyWait)

	for {
		err = d.health(ctx)
		if err == nil {
			return b.deliverVars(ctx, s, d)
		}

		if !core.IsCode(err, core.CodeUnavailable) {
			// Refused, not late: the session cannot be used as a box. End
			// it, so that this is a creation that created nothing.
			_ = b.Stop(ctx, s)

			return err
		}

		if !b.now().Before(deadline) {
			// A session whose daemon does not answer may still become
			// ready: the result is unknown and Start may be repeated.
			return core.Unavailable("the box did not become ready", 2*time.Second, err)
		}

		select {
		case <-ctx.Done():
			return core.Unavailable("the box did not become ready", 2*time.Second, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// SupportsEnv implements box.EnvBackend: the daemon sets the variables; the
// command mode has nowhere to keep them.
func (b *Backend) SupportsEnv(env *config.Environment) bool {
	return daemonOf(env) == daemonBoxd
}

// deliverVars hands the environment variables of a new box to its daemon
// through envd's POST /init (reference/sources/e2b/spec/envd/envd.yaml). The
// call is repeatable, like the rest of Start. Without variables nothing is
// sent, so an image whose daemon has no /init keeps working.
func (b *Backend) deliverVars(ctx context.Context, s box.Session, d *daemon) error {
	if len(s.Vars) == 0 {
		return nil
	}

	body, err := json.Marshal(map[string]any{"envVars": s.Vars})
	if err != nil {
		return core.Internal(err)
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resp, err := d.do(ctx, http.MethodPost, "/init", nil, http.Header{"Content-Type": {"application/json"}},
		bytes.NewReader(body))
	if err != nil {
		// Not delivered for certain, or unknown: Start may be repeated.
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode < http.StatusMultipleChoices:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		// The box would run without what the caller asked for. End it,
		// so that this is a creation that created nothing.
		_ = b.Stop(ctx, s)

		return core.Unsupported(
			"the image of environment %q cannot take environment variables: its daemon is older than boxd 0.3.0",
			s.Env.Name)
	case resp.StatusCode == http.StatusBadRequest:
		_ = b.Stop(ctx, s)

		return core.Invalid("the box refused the environment variables")
	}

	return core.Unavailable("the box did not take its environment variables", time.Second,
		fmt.Errorf("runtime: daemon init: status %d", resp.StatusCode))
}

// Daemon implements box.DaemonBackend: the daemon of the box as an HTTP
// target, for the E2B data plane. Each request is authenticated for the hop
// like every other one, names the box's session, and carries none of the
// daemon's steering headers a caller sent.
func (b *Backend) Daemon(ctx context.Context, s box.Session, opts box.DaemonOptions) (*box.PortTarget, error) {
	if daemonOf(s.Env) != daemonBoxd {
		return nil, core.Unsupported("environment %q has no box daemon", s.Env.Name)
	}

	d, err := b.daemon(ctx, s)
	if err != nil {
		return nil, err
	}

	return &box.PortTarget{
		BaseURL:   d.base.String(),
		Transport: &daemonHop{next: d.hc.Transport, session: d.session, noTerminal: opts.NoTerminal},
	}, nil
}

// daemonHop is the transport of a daemon target.
type daemonHop struct {
	next       http.RoundTripper
	session    string
	noTerminal bool
}

// RoundTrip implements http.RoundTripper. An answer that shows the box's
// session to be gone (the proxy's 404, or a daemon that was initialised for
// another session) is returned as box.ErrSessionGone.
func (h *daemonHop) RoundTrip(in *http.Request) (*http.Response, error) {
	req := in.Clone(in.Context())

	for name := range req.Header {
		if len(name) >= len(daemonHeaderPrefix) && strings.EqualFold(name[:len(daemonHeaderPrefix)], daemonHeaderPrefix) {
			req.Header.Del(name)
		}
	}

	if h.session != "" {
		req.Header.Set(sessionHeader, h.session)
	}

	if h.noTerminal {
		req.Header.Set(noTerminalHeader, "1")
	}

	req.Header.Set(detachHeader, "1")

	resp, err := h.next.RoundTrip(req)
	if err != nil {
		return nil, err //nolint:wrapcheck // a transparent transport
	}

	box.NoteAWSRequest(in.Context(), resp.Header.Get(requestIDHeader))

	gone := otherSession(resp)
	if gone == nil {
		if perr := proxyError(resp); errors.Is(perr, box.ErrSessionGone) {
			gone = perr
		}
	}

	if gone != nil {
		_ = resp.Body.Close()

		return nil, gone
	}

	return resp, nil
}

// endpointOf returns the session endpoint of a box: the recorded one, or,
// when Start never recorded it, the one the repeatable initialisation
// returns again.
func (b *Backend) endpointOf(ctx context.Context, s box.Session) (string, error) {
	if e := s.Record.Downstream[keyEndpoint]; e != "" {
		return e, nil
	}

	t, err := targetOf(s)
	if err != nil {
		return "", err
	}

	ac, err := b.agentCore(ctx, s, b)
	if err != nil {
		return "", err
	}

	if box.HasWorkspace(s.Record) {
		// The initialisation of a box with a workspace is sent by Start
		// alone, with the workspace: one without it would settle a new
		// session as a box on its own disk under this box's name.
		return "", core.Unavailable("the box is not ready", 2*time.Second, nil)
	}

	endpoint, _, err := ac.invoke(ctx, t, initPayload(t))
	if err != nil {
		return "", awsErr(err, "initialise the session")
	}

	if endpoint == "" {
		return "", core.Unsupported("environment %q returned no session endpoint", s.Env.Name)
	}

	if s.Record.Downstream == nil {
		s.Record.Downstream = map[string]string{}
	}

	s.Record.Downstream[keyEndpoint] = endpoint

	return endpoint, nil
}

// daemon returns the client of the daemon in the box of s.
func (b *Backend) daemon(ctx context.Context, s box.Session) (*daemon, error) {
	d, err := b.portClient(ctx, s, daemonPortOf(s.Env))
	if err != nil {
		return nil, err
	}

	d.session = s.Record.Downstream[keySessionID]

	return d, nil
}

func (b *Backend) portClient(ctx context.Context, s box.Session, port int) (*daemon, error) {
	endpoint, err := b.endpointOf(ctx, s)
	if err != nil {
		return nil, err
	}

	base, err := b.portBase(endpoint, port)
	if err != nil {
		return nil, err
	}

	return &daemon{
		base: base,
		hc: &http.Client{
			Transport: b.newHopTransport(s, base.Host),
			// A redirect would need a new signature, and the daemon sends
			// none.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Port implements box.PortBackend: a declared port of the box, reached
// through the session endpoint. Only ports the environment lists; the
// daemon's own port is never one of them.
func (b *Backend) Port(ctx context.Context, s box.Session, port int) (*box.PortTarget, error) {
	if daemonOf(s.Env) != daemonBoxd || !slices.Contains(s.Env.Runtime.Ports, port) || port == daemonPortOf(s.Env) {
		return nil, core.NotFound("port")
	}

	d, err := b.portClient(ctx, s, port)
	if err != nil {
		return nil, err
	}

	return &box.PortTarget{BaseURL: d.base.String(), Transport: d.hc.Transport}, nil
}

// do sends one request to the daemon and maps the proxy's own errors.
func (d *daemon) do(
	ctx context.Context, method, path string, query url.Values, header http.Header, body io.Reader,
) (*http.Response, error) {
	u := *d.base
	u.Path = path
	u.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, core.Internal(err)
	}

	for k, v := range header {
		req.Header[k] = v
	}

	if d.session != "" {
		req.Header.Set(sessionHeader, d.session)
	}

	resp, err := d.hc.Do(req)
	if err != nil {
		// A request agentbox could not authenticate was never sent.
		var coreErr *core.Error
		if errors.As(err, &coreErr) {
			return nil, coreErr
		}

		return nil, core.Unavailable("the box did not answer; the result is not known", 2*time.Second, err)
	}

	// The proxy names every request, also the ones it refuses.
	box.NoteAWSRequest(ctx, resp.Header.Get(requestIDHeader))

	perr := proxyError(resp)
	if perr == nil {
		perr = otherSession(resp)
	}

	if perr != nil {
		_ = resp.Body.Close()

		return nil, perr
	}

	return resp, nil
}

// otherSession reports the daemon's answer that it is not the session the
// request names: the box's session has ended and this is a new one.
func otherSession(resp *http.Response) error {
	if resp.StatusCode != http.StatusGone {
		return nil
	}

	switch resp.Header.Get(daemonErrorHeader) {
	case sessionMismatch:
		return fmt.Errorf("runtime: the daemon answers for another session: %w", box.ErrSessionGone)
	case workspaceFlushed:
		return fmt.Errorf("runtime: the box has been flushed and is ending: %w", box.ErrSessionGone)
	}

	return nil
}

// proxyError maps an answer of the AgentCore proxy itself (it carries the
// error header and no body) to an error
// (reference/sources/aws-agentcore-devguide/runtime-session-endpoints.md,
// "Handling proxy errors").
func proxyError(resp *http.Response) error {
	kind := resp.Header.Get(errorHeader)
	if kind == "" {
		return nil
	}

	cause := fmt.Errorf("runtime: session endpoint: %d %s", resp.StatusCode, kind)

	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %w", cause, box.ErrSessionGone)
	case http.StatusTooManyRequests:
		q := core.Quota("the environment is at capacity; retry later", 2*time.Second)
		q.Cause = cause

		return q
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		// Agentbox's configuration or permissions, not the caller's request.
		return core.Internal(cause)
	}

	return core.Unavailable("the box did not answer; the result is not known", 2*time.Second, cause)
}

// health asks the daemon whether it is up.
func (d *daemon) health(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resp, err := d.do(ctx, http.MethodGet, "/health", nil, nil, nil)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusBadRequest {
		return core.Unavailable("the box is not ready", time.Second,
			fmt.Errorf("runtime: daemon health: %d", resp.StatusCode))
	}

	return nil
}

// connectError is the error of a Connect call.
type connectError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// asCore maps a daemon error to a core error. The message is the daemon's
// own, about a path or a process in the caller's box.
func (e *connectError) asCore() error {
	switch e.Code {
	case "not_found":
		return core.NotFound("file or directory")
	case "invalid_argument", "permission_denied", "failed_precondition", "out_of_range":
		return core.Invalid("%s", e.Message)
	case "already_exists":
		return core.Conflict("%s", e.Message)
	case "unimplemented":
		return core.Unsupported("the box daemon does not support this operation")
	case "deadline_exceeded", "canceled", "unavailable", "aborted":
		return core.Unavailable("the box did not finish the operation", time.Second, errors.New(e.Code+": "+e.Message))
	}

	return core.Internal(errors.New("runtime: daemon: " + e.Code + ": " + e.Message))
}

// unary calls a unary Connect method with JSON.
func (d *daemon) unary(ctx context.Context, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return core.Internal(err)
	}

	resp, err := d.do(ctx, http.MethodPost, "/"+method, nil, http.Header{
		"Content-Type":             {"application/json"},
		"Connect-Protocol-Version": {"1"},
	}, bytes.NewReader(body))
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEnvelope))
	if err != nil {
		return core.Unavailable("the box did not answer; the result is not known", 2*time.Second, err)
	}

	if resp.StatusCode != http.StatusOK {
		var ce connectError
		if json.Unmarshal(raw, &ce) != nil || ce.Code == "" {
			return core.Internal(fmt.Errorf("runtime: daemon %s: status %d", method, resp.StatusCode))
		}

		return ce.asCore()
	}

	if out == nil {
		return nil
	}

	err = json.Unmarshal(raw, out)
	if err != nil {
		return core.Internal(fmt.Errorf("runtime: daemon %s: %w", method, err))
	}

	return nil
}

// processEvent is process.ProcessEvent in the Protobuf JSON mapping; bytes
// are base64.
type processEvent struct {
	Event struct {
		Start *struct {
			Pid uint32 `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout []byte `json:"stdout"`
			Stderr []byte `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode int    `json:"exitCode"`
			Status   string `json:"status"`
			Error    string `json:"error"`
		} `json:"end"`
	} `json:"event"`
}

// exec runs a command through process.Process/Start and streams its events.
// The Connect timeout ends the process in the box. With input the process
// has a standard input, fed from the channel (stdin.go).
func (d *daemon) exec(
	ctx context.Context, command, workdir string, timeout time.Duration,
	input <-chan box.CommandInput, emit func(box.Event),
) error {
	msg, err := json.Marshal(map[string]any{
		"process": map[string]any{"cmd": "/bin/bash", "args": []string{"-c", command}, "cwd": workdir},
		"stdin":   input != nil,
	})
	if err != nil {
		return core.Internal(err)
	}

	envelope := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(envelope[1:], uint32(len(msg))) //nolint:gosec // a command is far below 4 GiB
	envelope = append(envelope, msg...)

	begin := time.Now()

	resp, err := d.do(ctx, http.MethodPost, "/process.Process/Start", nil, http.Header{
		"Content-Type":             {"application/connect+json"},
		"Connect-Protocol-Version": {"1"},
		"Connect-Timeout-Ms":       {strconv.FormatInt(timeout.Milliseconds(), 10)},
	}, bytes.NewReader(envelope))
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		var ce connectError

		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		if json.Unmarshal(raw, &ce) == nil && ce.Code != "" {
			return ce.asCore()
		}

		return core.Internal(fmt.Errorf("runtime: daemon Start: status %d", resp.StatusCode))
	}

	unknown := func(cause error) error {
		return core.Unavailable("the connection to the box ended; the result of the command is not known", 0, cause)
	}

	r := bufio.NewReader(resp.Body)

	// The feeder of the process's standard input ends with this call.
	var feeder stdinFeeder
	defer feeder.stop()

	for {
		var head [5]byte

		_, err = io.ReadFull(r, head[:])
		if err != nil {
			return unknown(err)
		}

		size := binary.BigEndian.Uint32(head[1:])
		if size > maxEnvelope {
			return unknown(errors.New("runtime: daemon sent an oversized message"))
		}

		raw := make([]byte, size)

		_, err = io.ReadFull(r, raw)
		if err != nil {
			return unknown(err)
		}

		if head[0]&0x02 != 0 { // end of stream without an end event
			var end struct {
				Error *connectError `json:"error"`
			}

			_ = json.Unmarshal(raw, &end)

			switch {
			case end.Error == nil:
				return unknown(errors.New("runtime: daemon ended the stream without an exit"))
			case end.Error.Code == "deadline_exceeded":
				emit(box.Event{Exit: &box.Exit{Code: -1, Error: "timed out", Duration: time.Since(begin)}})

				return nil
			}

			return end.Error.asCore()
		}

		var ev processEvent

		err = json.Unmarshal(raw, &ev)
		if err != nil {
			return unknown(err)
		}

		switch {
		case ev.Event.Start != nil:
			feeder.start(ctx, d, ev.Event.Start.Pid, input)
		case ev.Event.Data != nil:
			if len(ev.Event.Data.Stdout) > 0 {
				emit(box.Event{Stdout: string(ev.Event.Data.Stdout)})
			}

			if len(ev.Event.Data.Stderr) > 0 {
				emit(box.Event{Stderr: string(ev.Event.Data.Stderr)})
			}
		case ev.Event.End != nil:
			emit(box.Event{Exit: &box.Exit{
				Code:     ev.Event.End.ExitCode,
				Error:    ev.Event.End.Error,
				Duration: time.Since(begin),
			}})

			return nil
		}
	}
}

func fileError(resp *http.Response, what string) error {
	var body struct {
		Message string `json:"message"`
	}

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = json.Unmarshal(raw, &body)

	switch resp.StatusCode {
	case http.StatusNotFound:
		return core.NotFound("file")
	case http.StatusBadRequest, http.StatusForbidden:
		if body.Message == "" {
			body.Message = "invalid path"
		}

		return core.Invalid("cannot %s the file: %s", what, body.Message)
	case http.StatusInsufficientStorage:
		return core.Invalid("cannot %s the file: the box is out of disk space", what)
	}

	return core.Internal(fmt.Errorf("runtime: daemon files: status %d", resp.StatusCode))
}

func (d *daemon) write(ctx context.Context, path string, data []byte) error {
	resp, err := d.do(ctx, http.MethodPost, "/files", url.Values{"path": {path}},
		http.Header{"Content-Type": {"application/octet-stream"}}, bytes.NewReader(data))
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fileError(resp, "write")
	}

	return nil
}

func (d *daemon) read(ctx context.Context, path string) ([]byte, error) {
	resp, err := d.do(ctx, http.MethodGet, "/files", url.Values{"path": {path}}, nil, nil)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fileError(resp, "read")
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFileSize+1))
	if err != nil {
		return nil, core.Unavailable("the file content arrived incomplete", time.Second, err)
	}

	if len(data) > maxFileSize {
		return nil, core.Invalid("the file is larger than %d MiB", maxFileSize>>20)
	}

	return data, nil
}

func (d *daemon) list(ctx context.Context, path string) ([]box.FileInfo, error) {
	var out struct {
		Entries []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			// int64 is a string in the Protobuf JSON mapping.
			Size json.Number `json:"size"`
		} `json:"entries"`
	}

	err := d.unary(ctx, "filesystem.Filesystem/ListDir", map[string]any{"path": path, "depth": 1}, &out)
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, core.NotFound("directory")
		}

		return nil, err
	}

	infos := make([]box.FileInfo, 0, len(out.Entries))

	for _, e := range out.Entries {
		size, _ := e.Size.Int64()
		infos = append(infos, box.FileInfo{Path: e.Path, Directory: e.Type == "FILE_TYPE_DIRECTORY", Size: size})
	}

	return infos, nil
}

func (d *daemon) remove(ctx context.Context, path string) error {
	err := d.unary(ctx, "filesystem.Filesystem/Remove", map[string]any{"path": path}, nil)
	if err != nil && !core.IsCode(err, core.CodeNotFound) {
		return err
	}

	return nil
}

// Shell implements box.ShellBackend: the daemon's terminal over WebSocket,
// through the session endpoint. The handshake is authenticated like every
// other request; ctx only bounds the handshake.
func (b *Backend) Shell(ctx context.Context, s box.Session, size box.TermSize) (box.ShellConn, error) {
	if daemonOf(s.Env) != daemonBoxd {
		return nil, core.Unsupported("environment %q has no interactive shell", s.Env.Name)
	}

	d, err := b.daemon(ctx, s)
	if err != nil {
		return nil, err
	}

	u := *d.base
	u.Path = "/shell"
	u.RawQuery = url.Values{
		"cols": {strconv.Itoa(size.Cols)},
		"rows": {strconv.Itoa(size.Rows)},
	}.Encode()

	//nolint:bodyclose // Dial closes the response body
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
		HTTPClient: d.hc,
		HTTPHeader: http.Header{sessionHeader: {d.session}},
	})
	if err != nil {
		if resp != nil {
			if perr := proxyError(resp); perr != nil {
				return nil, perr
			}

			if perr := otherSession(resp); perr != nil {
				return nil, perr
			}
		}

		var coreErr *core.Error
		if errors.As(err, &coreErr) {
			return nil, coreErr
		}

		return nil, core.Unavailable("the shell of the box could not be opened", time.Second, err)
	}

	conn.SetReadLimit(1 << 20)

	sctx, cancel := context.WithCancel(context.Background())
	c := &shellConn{conn: conn, ctx: sctx, cancel: cancel}

	go c.keepAlive(b.shellKeepAlive)

	return c, nil
}

// defaultShellKeepAlive is well inside the 60 s after which the session
// endpoint closes a WebSocket that carried no message.
const defaultShellKeepAlive = 20 * time.Second

// shellKeepAliveMessage is a text frame of a type the daemon does not know.
// boxd reads text frames as controls and acts only on "resize", so this one
// changes nothing in the box: no input, no output, no size.
var shellKeepAliveMessage = []byte(`{"type":"keepalive"}`)

// keepAlive sends a message to the daemon every interval until the
// connection ends.
//
// The session endpoint of AgentCore closes a WebSocket on which no message
// went either way for 60 s, and closes it normally: a shell at a prompt
// nobody types at looked exactly like a shell that had exited. A message
// from this side is what was measured to keep the connection (a resize every
// 20 s did). It is a message and not a WebSocket ping because that is the
// kind of traffic that was measured.
func (c *shellConn) keepAlive(every time.Duration) {
	if every <= 0 {
		return
	}

	tick := time.NewTicker(every)
	defer tick.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-tick.C:
		}

		if c.conn.Write(c.ctx, websocket.MessageText, shellKeepAliveMessage) != nil {
			// The connection is over; Read reports how.
			return
		}
	}
}

// shellConn is box.ShellConn over the daemon's WebSocket: binary frames are
// terminal bytes, a JSON text frame resizes.
type shellConn struct {
	conn   *websocket.Conn
	ctx    context.Context //nolint:containedctx // the lifetime of the connection
	cancel context.CancelFunc
	rest   []byte
}

// Read implements box.ShellConn. It returns io.EOF when the shell exits.
func (c *shellConn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		typ, data, err := c.conn.Read(c.ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				return 0, io.EOF
			}

			return 0, fmt.Errorf("runtime: shell: %w", err)
		}

		if typ == websocket.MessageBinary {
			c.rest = data
		}
	}

	n := copy(p, c.rest)
	c.rest = c.rest[n:]

	return n, nil
}

// Write implements box.ShellConn.
func (c *shellConn) Write(p []byte) (int, error) {
	err := c.conn.Write(c.ctx, websocket.MessageBinary, p)
	if err != nil {
		return 0, fmt.Errorf("runtime: shell: %w", err)
	}

	return len(p), nil
}

// Resize implements box.ShellConn.
func (c *shellConn) Resize(size box.TermSize) error {
	msg, _ := json.Marshal(map[string]any{"type": "resize", "cols": size.Cols, "rows": size.Rows})

	err := c.conn.Write(c.ctx, websocket.MessageText, msg)
	if err != nil {
		return fmt.Errorf("runtime: shell: %w", err)
	}

	return nil
}

// Close implements box.ShellConn. The daemon ends the shell with the
// connection.
func (c *shellConn) Close() error {
	defer c.cancel()

	return c.conn.Close(websocket.StatusNormalClosure, "") //nolint:wrapcheck // nothing to add
}
