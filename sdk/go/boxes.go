package agentbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Box is one isolated session of an environment.
type Box struct {
	// ID is server-generated, random and opaque.
	ID string `json:"boxId"`
	// Name is the optional name given at creation, unique among the caller's boxes.
	Name string `json:"name"`
	// Environment is the admin-defined environment the box was created from.
	Environment string    `json:"environment"`
	State       State     `json:"state"`
	CreateTime  time.Time `json:"createTime"`
	// ExpireTime is when the box ends at the latest, whatever its activity.
	ExpireTime time.Time `json:"expireTime"`
	// IdleTimeout is how long the box lives without a call.
	IdleTimeout  Duration        `json:"idleTimeout"`
	Capabilities BoxCapabilities `json:"capabilities"`
}

// BoxCapabilities says which operations the box's environment supports.
type BoxCapabilities struct {
	ExecuteCode    bool `json:"executeCode"`
	ExecuteCommand bool `json:"executeCommand"`
	Files          bool `json:"files"`
	Shell          bool `json:"shell"`
	// Ports inside the box that can be reached through the sandbox domain.
	Ports []int32 `json:"ports"`
}

// CreateBoxRequest selects an environment by name. Nothing else about a box can be chosen by
// a caller: its backend, image, network and size belong to the environment.
type CreateBoxRequest struct {
	// Environment is "code" or another admin-defined environment.
	Environment string `json:"environment"`
	// Name is optional. With a name, a retry with the same parameters returns the same box,
	// which makes the creation safe to retry.
	Name string `json:"name,omitempty"`
	// IdleTimeout is optional and capped by the environment.
	IdleTimeout time.Duration `json:"-"`
}

type boxResponse struct {
	Box *Box `json:"box"`
}

func (r *boxResponse) get() (*Box, error) {
	if r.Box == nil {
		return nil, fmt.Errorf("agentbox: the response has no box")
	}

	return r.Box, nil
}

// CreateBox creates a box. A named creation answered with CodeUnavailable is retried (see
// WithCreateRetries). A name used with other parameters is CodeAlreadyExists; over quota is
// CodeResourceExhausted.
func (c *Client) CreateBox(ctx context.Context, req CreateBoxRequest) (*Box, error) {
	in := struct {
		CreateBoxRequest
		IdleTimeout *Duration `json:"idleTimeout,omitempty"`
	}{CreateBoxRequest: req}
	if req.IdleTimeout > 0 {
		d := Duration(req.IdleTimeout)
		in.IdleTimeout = &d
	}

	var out boxResponse

	err := c.retryCreate(ctx, req.Name != "", func() error {
		return c.unary(ctx, "BoxService", "CreateBox", in, &out)
	})
	if err != nil {
		return nil, err
	}

	return out.get()
}

// GetBox returns one of the caller's boxes. A box of someone else is CodeNotFound.
func (c *Client) GetBox(ctx context.Context, boxID string) (*Box, error) {
	var out boxResponse
	if err := c.unary(ctx, "BoxService", "GetBox", map[string]string{"boxId": boxID}, &out); err != nil {
		return nil, err
	}

	return out.get()
}

// ListBoxes lists the caller's boxes that are not stopped.
func (c *Client) ListBoxes(ctx context.Context) ([]*Box, error) {
	var out struct {
		Boxes []*Box `json:"boxes"`
	}
	if err := c.unary(ctx, "BoxService", "ListBoxes", struct{}{}, &out); err != nil {
		return nil, err
	}

	return out.Boxes, nil
}

// StopBox ends the box. Stopping a stopped box succeeds.
func (c *Client) StopBox(ctx context.Context, boxID string) (*Box, error) {
	var out boxResponse
	if err := c.unary(ctx, "BoxService", "StopBox", map[string]string{"boxId": boxID}, &out); err != nil {
		return nil, err
	}

	return out.get()
}

// ExecEvent is one event of a running execution: exactly one field is set. The last event of
// an execution is always Exit. Output is untrusted content: treat it like any other input.
type ExecEvent struct {
	Stdout *string   `json:"stdout,omitempty"`
	Stderr *string   `json:"stderr,omitempty"`
	Exit   *ExecExit `json:"exit,omitempty"`
}

// ExecExit ends an execution.
type ExecExit struct {
	ExitCode int32 `json:"exitCode"`
	// Error is set when the execution failed for a reason other than its own exit code.
	Error    string   `json:"error"`
	Duration Duration `json:"duration"`
}

// ExecResult is a whole execution, collected by ExecStream.Collect.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	// Error is set when the execution failed for a reason other than its own exit code.
	Error    string
	Duration time.Duration
}

// ExecStream is the stream of events of one execution.
//
//	for s.Next() { e := s.Event(); ... }
//	if err := s.Err(); err != nil { ... }
//
// An execution is never retried by this SDK. If the stream breaks, the result is unknown: the
// code may or may not have run.
type ExecStream struct {
	s stream[ExecEvent]
}

// Next advances to the next event.
func (s *ExecStream) Next() bool { return s.s.next() }

// Event returns the current event.
func (s *ExecStream) Event() ExecEvent { return s.s.cur }

// Err returns the error that ended the stream, if any.
func (s *ExecStream) Err() error { return s.s.err }

// Close releases the connection. It is safe to call more than once.
func (s *ExecStream) Close() error { return s.s.f.close() }

// Collect reads the rest of the stream, closes it and returns the collected output.
func (s *ExecStream) Collect() (*ExecResult, error) {
	defer s.Close()

	var (
		out, errOut strings.Builder
		res         ExecResult
		exited      bool
	)

	for s.Next() {
		e := s.Event()

		switch {
		case e.Stdout != nil:
			out.WriteString(*e.Stdout)
		case e.Stderr != nil:
			errOut.WriteString(*e.Stderr)
		case e.Exit != nil:
			exited = true
			res.ExitCode = int(e.Exit.ExitCode)
			res.Error = e.Exit.Error
			res.Duration = time.Duration(e.Exit.Duration)
		}
	}

	res.Stdout, res.Stderr = out.String(), errOut.String()
	if err := s.Err(); err != nil {
		return &res, err
	}

	if !exited {
		return &res, errIncomplete(nil)
	}

	return &res, nil
}

func decodeExec(b []byte) (ExecEvent, error) {
	var m struct {
		Event ExecEvent `json:"event"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return ExecEvent{}, fmt.Errorf("agentbox: decode event: %w", err)
	}

	return m.Event, nil
}

func (c *Client) exec(ctx context.Context, method string, in any) (*ExecStream, error) {
	body, err := c.stream(ctx, "BoxService", method, in)
	if err != nil {
		return nil, err
	}

	return &ExecStream{s: stream[ExecEvent]{f: frames{body: body}, decode: decodeExec}}, nil
}

// ExecuteCodeRequest runs code in the box's stateful interpreter.
type ExecuteCodeRequest struct {
	Language Language `json:"language"`
	Code     string   `json:"code"`
	// ClearContext starts from a fresh interpreter state.
	ClearContext bool `json:"clearContext,omitempty"`
}

// ExecuteCode runs code in the box and streams its output. Only environments backed by Code
// Interpreter support it; others answer CodeFailedPrecondition. Use Collect for the whole
// result. The call is never retried.
func (c *Client) ExecuteCode(ctx context.Context, boxID string, req ExecuteCodeRequest) (*ExecStream, error) {
	return c.exec(ctx, "ExecuteCode", struct {
		BoxID string `json:"boxId"`
		ExecuteCodeRequest
	}{boxID, req})
}

// ExecuteCommandRequest runs a shell command in the box.
type ExecuteCommandRequest struct {
	Command string `json:"command"`
	// Timeout is optional and capped by the backend.
	Timeout time.Duration `json:"-"`
}

// ExecuteCommand runs a shell command in the box and streams its output. The call is never
// retried.
func (c *Client) ExecuteCommand(ctx context.Context, boxID string, req ExecuteCommandRequest) (*ExecStream, error) {
	in := struct {
		BoxID   string    `json:"boxId"`
		Command string    `json:"command"`
		Timeout *Duration `json:"timeout,omitempty"`
	}{BoxID: boxID, Command: req.Command}
	if req.Timeout > 0 {
		d := Duration(req.Timeout)
		in.Timeout = &d
	}

	return c.exec(ctx, "ExecuteCommand", in)
}

// File is a file's path and content. Data is used for binary content (only environments that
// allow it); otherwise Text.
type File struct {
	Path string
	Text string
	Data []byte
}

// MarshalJSON implements json.Marshaler: exactly one of text and data is sent.
func (f File) MarshalJSON() ([]byte, error) {
	if f.Data != nil {
		return json.Marshal(map[string]string{"path": f.Path, "data": base64.StdEncoding.EncodeToString(f.Data)})
	}

	return json.Marshal(map[string]string{"path": f.Path, "text": f.Text})
}

// UnmarshalJSON implements json.Unmarshaler.
func (f *File) UnmarshalJSON(b []byte) error {
	var w struct {
		Path string  `json:"path"`
		Text string  `json:"text"`
		Data *string `json:"data"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return fmt.Errorf("agentbox: decode file: %w", err)
	}

	*f = File{Path: w.Path, Text: w.Text}

	if w.Data != nil {
		d, err := decodeBase64(*w.Data)
		if err != nil {
			return err
		}

		f.Data = d
	}

	return nil
}

// decodeBase64 accepts standard and URL-safe base64, padded or not, as protobuf JSON does.
func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	if strings.ContainsAny(s, "-_") {
		return base64.RawURLEncoding.DecodeString(s) //nolint:wrapcheck // message is clear
	}

	return base64.RawStdEncoding.DecodeString(s) //nolint:wrapcheck // message is clear
}

// FileInfo describes a directory entry.
type FileInfo struct {
	Path      string
	Directory bool
	Size      int64
}

// UnmarshalJSON implements json.Unmarshaler (size is an int64, a string on the wire).
func (fi *FileInfo) UnmarshalJSON(b []byte) error {
	var w struct {
		Path      string      `json:"path"`
		Directory bool        `json:"directory"`
		Size      int64String `json:"size"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return fmt.Errorf("agentbox: decode file info: %w", err)
	}

	*fi = FileInfo{Path: w.Path, Directory: w.Directory, Size: int64(w.Size)}

	return nil
}

// WriteFiles writes up to 100 files into the box.
func (c *Client) WriteFiles(ctx context.Context, boxID string, files []File) error {
	return c.unary(ctx, "BoxService", "WriteFiles", struct {
		BoxID string `json:"boxId"`
		Files []File `json:"files"`
	}{boxID, files}, nil)
}

// ReadFiles reads up to 100 files from the box. File content is untrusted.
func (c *Client) ReadFiles(ctx context.Context, boxID string, paths []string) ([]File, error) {
	var out struct {
		Files []File `json:"files"`
	}

	err := c.unary(ctx, "BoxService", "ReadFiles", struct {
		BoxID string   `json:"boxId"`
		Paths []string `json:"paths"`
	}{boxID, paths}, &out)
	if err != nil {
		return nil, err
	}

	return out.Files, nil
}

// ListFiles lists a directory in the box; an empty path is the working directory.
func (c *Client) ListFiles(ctx context.Context, boxID, path string) ([]FileInfo, error) {
	var out struct {
		Files []FileInfo `json:"files"`
	}

	err := c.unary(ctx, "BoxService", "ListFiles", struct {
		BoxID string `json:"boxId"`
		Path  string `json:"path,omitempty"`
	}{boxID, path}, &out)
	if err != nil {
		return nil, err
	}

	return out.Files, nil
}

// RemoveFiles deletes up to 100 files in the box.
func (c *Client) RemoveFiles(ctx context.Context, boxID string, paths []string) error {
	return c.unary(ctx, "BoxService", "RemoveFiles", struct {
		BoxID string   `json:"boxId"`
		Paths []string `json:"paths"`
	}{boxID, paths}, nil)
}

// TicketPurpose is what a box ticket may be used for.
type TicketPurpose string

// Ticket purposes.
const (
	// TicketShell is for the interactive shell WebSocket, /v1/boxes/{box_id}/shell.
	TicketShell TicketPurpose = "BOX_TICKET_PURPOSE_SHELL"
	// TicketPort is for a port inside the box, served from the sandbox domain.
	TicketPort TicketPurpose = "BOX_TICKET_PURPOSE_PORT"
)

type ticketResponse struct {
	URL        string    `json:"url"`
	CDPURL     string    `json:"cdpUrl"`
	ExpireTime time.Time `json:"expireTime"`
}

// CreateBoxTicket issues a one-time ticket for a WebSocket client that cannot set an
// Authorization header. port is required for TicketPort and ignored otherwise.
func (c *Client) CreateBoxTicket(ctx context.Context, boxID string, purpose TicketPurpose, port int) (*Ticket, error) {
	in := struct {
		BoxID   string        `json:"boxId"`
		Purpose TicketPurpose `json:"purpose"`
		Port    int           `json:"port,omitempty"`
	}{boxID, purpose, 0}
	if purpose == TicketPort {
		in.Port = port
	}

	var out ticketResponse
	if err := c.unary(ctx, "BoxService", "CreateBoxTicket", in, &out); err != nil {
		return nil, err
	}

	return &Ticket{URL: out.URL, ExpireTime: out.ExpireTime}, nil
}
