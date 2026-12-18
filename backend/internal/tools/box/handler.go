package box

import (
	"context"
	"time"

	"github.com/ti/common-go/grpcmux"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/aws300/agentbox/backend/internal/core"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// Handler is the transport layer of agentbox.v1.BoxService: it converts
// between protobuf and the box API and maps *core.Error to an RPC status. It
// has no logic and no identity of its own: the caller is the principal the
// token middleware put in the context.
type Handler struct {
	agentboxv1.UnimplementedBoxServiceServer

	api     API
	tickets *Tickets
	// limits bound the bidirectional streams (stream.go).
	limits streamLimits
}

var _ agentboxv1.BoxServiceServer = (*Handler)(nil)

// HandlerOption configures a Handler.
type HandlerOption func(*Handler)

// WithStreamStall sets how long one message of a bidirectional stream may
// wait to be taken by the caller before the stream is ended (slow_reader).
// Default 30 s.
func WithStreamStall(d time.Duration) HandlerOption {
	return func(h *Handler) {
		if d > 0 {
			h.limits.stall = d
		}
	}
}

// WithMaxStreamAge sets how long a bidirectional stream lasts at most
// (max_stream_age). Default one hour, which is also where AgentCore ends a
// streaming connection to a box.
func WithMaxStreamAge(d time.Duration) HandlerOption {
	return func(h *Handler) {
		if d > 0 {
			h.limits.maxAge = d
		}
	}
}

// NewHandler returns the BoxService server. tickets may be nil, which turns
// CreateBoxTicket off.
func NewHandler(api API, tickets *Tickets, opts ...HandlerOption) *Handler {
	h := &Handler{api: api, tickets: tickets, limits: defaultStreamLimits()}

	for _, opt := range opts {
		opt(h)
	}

	return h
}

// Register serves BoxService on gs over native gRPC and, on the HTTP port,
// over Connect, gRPC-Web and the REST routes of its google.api.http
// annotations. The two bidirectional streams have no REST route; with
// grpcmux.WithConnectWebSocket they are also served as Connect over
// WebSocket.
func Register(gs *grpcmux.Server, api API, tickets *Tickets, opts ...HandlerOption) {
	h := NewHandler(api, tickets, opts...)
	agentboxv1.RegisterBoxServiceServer(gs, h)
	agentboxv1connect.RegisterBoxServiceHandler(gs.ConnectServer(), connectHandler{h})
}

// rpcError maps an error of the box API to an RPC status. A retry hint
// travels as google.rpc.RetryInfo. Anything that is not an *core.Error is
// reported as an internal error without its text.
func rpcError(err error) error {
	if err == nil {
		return nil
	}

	e := core.AsError(err)
	st := e.GRPCStatus()

	if e.RetryAfter > 0 {
		with, derr := st.WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(e.RetryAfter)})
		if derr == nil {
			st = with
		}
	}

	return st.Err()
}

// CreateBox implements BoxService.
func (h *Handler) CreateBox(
	ctx context.Context, req *agentboxv1.CreateBoxRequest,
) (*agentboxv1.CreateBoxResponse, error) {
	b, err := h.api.Create(ctx, CreateRequest{
		Environment: req.GetEnvironment(),
		Name:        req.GetName(),
		IdleTimeout: req.GetIdleTimeout().AsDuration(),
		// The only entrance that passes a grant on.
		WorkspaceGrant: req.GetWorkspaceGrant(),
	})
	if err != nil {
		return nil, rpcError(err)
	}

	return &agentboxv1.CreateBoxResponse{Box: boxToProto(b)}, nil
}

// GetBox implements BoxService.
func (h *Handler) GetBox(ctx context.Context, req *agentboxv1.GetBoxRequest) (*agentboxv1.GetBoxResponse, error) {
	b, err := h.api.Get(ctx, req.GetBoxId())
	if err != nil {
		return nil, rpcError(err)
	}

	return &agentboxv1.GetBoxResponse{Box: boxToProto(b)}, nil
}

// ListBoxes implements BoxService.
func (h *Handler) ListBoxes(
	ctx context.Context, _ *agentboxv1.ListBoxesRequest,
) (*agentboxv1.ListBoxesResponse, error) {
	boxes, err := h.api.List(ctx)
	if err != nil {
		return nil, rpcError(err)
	}

	out := &agentboxv1.ListBoxesResponse{Boxes: make([]*agentboxv1.Box, 0, len(boxes))}
	for _, b := range boxes {
		out.Boxes = append(out.Boxes, boxToProto(b))
	}

	return out, nil
}

// StopBox implements BoxService.
func (h *Handler) StopBox(ctx context.Context, req *agentboxv1.StopBoxRequest) (*agentboxv1.StopBoxResponse, error) {
	b, err := h.api.Stop(ctx, req.GetBoxId())
	if err != nil {
		return nil, rpcError(err)
	}

	return &agentboxv1.StopBoxResponse{Box: boxToProto(b)}, nil
}

// ExecuteCode implements BoxService over gRPC.
func (h *Handler) ExecuteCode(
	req *agentboxv1.ExecuteCodeRequest, stream grpc.ServerStreamingServer[agentboxv1.ExecuteCodeResponse],
) error {
	return h.executeCode(stream.Context(), req, stream.Send)
}

func (h *Handler) executeCode(
	ctx context.Context, req *agentboxv1.ExecuteCodeRequest, send func(*agentboxv1.ExecuteCodeResponse) error,
) error {
	lang, err := languageFromProto(req.GetLanguage())
	if err != nil {
		return rpcError(err)
	}

	creq := CodeRequest{Language: lang, Code: req.GetCode(), ClearContext: req.GetClearContext()}

	return relay(ctx, func(ctx context.Context, emit func(Event)) error {
		return h.api.ExecuteCode(ctx, req.GetBoxId(), creq, emit)
	}, func(ev *agentboxv1.ExecEvent) error {
		return send(&agentboxv1.ExecuteCodeResponse{Event: ev})
	})
}

// ExecuteCommand implements BoxService over gRPC.
func (h *Handler) ExecuteCommand(
	req *agentboxv1.ExecuteCommandRequest, stream grpc.ServerStreamingServer[agentboxv1.ExecuteCommandResponse],
) error {
	return h.executeCommand(stream.Context(), req, stream.Send)
}

func (h *Handler) executeCommand(
	ctx context.Context, req *agentboxv1.ExecuteCommandRequest, send func(*agentboxv1.ExecuteCommandResponse) error,
) error {
	creq := CommandRequest{Command: req.GetCommand(), Timeout: req.GetTimeout().AsDuration()}

	return relay(ctx, func(ctx context.Context, emit func(Event)) error {
		return h.api.ExecuteCommand(ctx, req.GetBoxId(), creq, emit)
	}, func(ev *agentboxv1.ExecEvent) error {
		return send(&agentboxv1.ExecuteCommandResponse{Event: ev})
	})
}

// relay runs an execution and forwards its events. When the client can no
// longer be written to, the execution's context is cancelled.
func relay(
	ctx context.Context, run func(context.Context, func(Event)) error, send func(*agentboxv1.ExecEvent) error,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var sendErr error

	err := run(ctx, func(ev Event) {
		if sendErr != nil {
			return
		}

		sendErr = send(eventToProto(ev))
		if sendErr != nil {
			cancel()
		}
	})
	if sendErr != nil {
		return sendErr
	}

	return rpcError(err)
}

// WriteFiles implements BoxService.
func (h *Handler) WriteFiles(
	ctx context.Context, req *agentboxv1.WriteFilesRequest,
) (*agentboxv1.WriteFilesResponse, error) {
	files := make([]File, 0, len(req.GetFiles()))
	for _, f := range req.GetFiles() {
		files = append(files, fileFromProto(f))
	}

	err := h.api.WriteFiles(ctx, req.GetBoxId(), files)
	if err != nil {
		return nil, rpcError(err)
	}

	return &agentboxv1.WriteFilesResponse{}, nil
}

// ReadFiles implements BoxService.
func (h *Handler) ReadFiles(
	ctx context.Context, req *agentboxv1.ReadFilesRequest,
) (*agentboxv1.ReadFilesResponse, error) {
	files, err := h.api.ReadFiles(ctx, req.GetBoxId(), req.GetPaths())
	if err != nil {
		return nil, rpcError(err)
	}

	out := &agentboxv1.ReadFilesResponse{Files: make([]*agentboxv1.File, 0, len(files))}
	for _, f := range files {
		out.Files = append(out.Files, fileToProto(f))
	}

	return out, nil
}

// ListFiles implements BoxService.
func (h *Handler) ListFiles(
	ctx context.Context, req *agentboxv1.ListFilesRequest,
) (*agentboxv1.ListFilesResponse, error) {
	infos, err := h.api.ListFiles(ctx, req.GetBoxId(), req.GetPath())
	if err != nil {
		return nil, rpcError(err)
	}

	out := &agentboxv1.ListFilesResponse{Files: make([]*agentboxv1.FileInfo, 0, len(infos))}
	for _, fi := range infos {
		out.Files = append(out.Files, &agentboxv1.FileInfo{Path: fi.Path, Directory: fi.Directory, Size: fi.Size})
	}

	return out, nil
}

// RemoveFiles implements BoxService.
func (h *Handler) RemoveFiles(
	ctx context.Context, req *agentboxv1.RemoveFilesRequest,
) (*agentboxv1.RemoveFilesResponse, error) {
	err := h.api.RemoveFiles(ctx, req.GetBoxId(), req.GetPaths())
	if err != nil {
		return nil, rpcError(err)
	}

	return &agentboxv1.RemoveFilesResponse{}, nil
}

// CreateBoxTicket implements BoxService.
func (h *Handler) CreateBoxTicket(
	ctx context.Context, req *agentboxv1.CreateBoxTicketRequest,
) (*agentboxv1.CreateBoxTicketResponse, error) {
	if h.tickets == nil {
		return nil, rpcError(core.NotImplemented("box tickets"))
	}

	if req.GetPurpose() != agentboxv1.BoxTicketPurpose_BOX_TICKET_PURPOSE_PORT {
		return nil, rpcError(core.Invalid("purpose must be BOX_TICKET_PURPOSE_PORT"))
	}

	address, expires, err := h.tickets.Issue(ctx, h.api, req.GetBoxId(), TicketPort, int(req.GetPort()))
	if err != nil {
		return nil, rpcError(err)
	}

	return &agentboxv1.CreateBoxTicketResponse{Url: address, ExpireTime: timestamppb.New(expires)}, nil
}

// connectHandler adapts Handler to connect-go's generated interface, which
// differs from the gRPC one only in the signature of the streaming methods.
type connectHandler struct {
	*Handler
}

var _ agentboxv1connect.BoxServiceHandler = connectHandler{}

// ExecuteCode implements BoxService for Connect and gRPC-Web.
func (h connectHandler) ExecuteCode(
	ctx context.Context, req *agentboxv1.ExecuteCodeRequest, stream agentboxv1connect.BoxServiceExecuteCodeServerStream,
) error {
	return h.executeCode(ctx, req, stream.Send)
}

// ExecuteCommand implements BoxService for Connect and gRPC-Web.
func (h connectHandler) ExecuteCommand(
	ctx context.Context, req *agentboxv1.ExecuteCommandRequest,
	stream agentboxv1connect.BoxServiceExecuteCommandServerStream,
) error {
	return h.executeCommand(ctx, req, stream.Send)
}

func boxToProto(b *Box) *agentboxv1.Box {
	ports := make([]int32, 0, len(b.Capabilities.Ports))
	for _, p := range b.Capabilities.Ports {
		ports = append(ports, int32(p)) //nolint:gosec // ports are validated configuration values
	}

	var workspace *agentboxv1.BoxWorkspace
	if b.Workspace != nil {
		workspace = &agentboxv1.BoxWorkspace{
			Type: b.Workspace.Type, MountPath: b.Workspace.MountPath, Mode: b.Workspace.Mode,
		}
	}

	return &agentboxv1.Box{
		Workspace:   workspace,
		BoxId:       b.ID,
		Name:        b.Name,
		Environment: b.Environment,
		State:       stateToProto(b.State),
		CreateTime:  timestamppb.New(b.CreatedAt),
		ExpireTime:  timestamppb.New(b.ExpiresAt),
		IdleTimeout: durationpb.New(b.IdleTimeout),
		Capabilities: &agentboxv1.BoxCapabilities{
			ExecuteCode:    b.Capabilities.ExecuteCode,
			ExecuteCommand: b.Capabilities.ExecuteCommand,
			Files:          b.Capabilities.Files,
			Shell:          b.Capabilities.Shell,
			Ports:          ports,
			Stdin:          b.Capabilities.Stdin,
		},
	}
}

func stateToProto(s core.State) agentboxv1.BoxState {
	switch s {
	case core.StateCreating:
		return agentboxv1.BoxState_BOX_STATE_CREATING
	case core.StateReady:
		return agentboxv1.BoxState_BOX_STATE_READY
	case core.StateStopping:
		return agentboxv1.BoxState_BOX_STATE_STOPPING
	case core.StateStopped:
		return agentboxv1.BoxState_BOX_STATE_STOPPED
	}

	return agentboxv1.BoxState_BOX_STATE_UNSPECIFIED
}

func languageFromProto(l agentboxv1.Language) (string, error) {
	switch l {
	case agentboxv1.Language_LANGUAGE_PYTHON:
		return LangPython, nil
	case agentboxv1.Language_LANGUAGE_JAVASCRIPT:
		return LangJavaScript, nil
	case agentboxv1.Language_LANGUAGE_TYPESCRIPT:
		return LangTypeScript, nil
	case agentboxv1.Language_LANGUAGE_UNSPECIFIED:
	}

	return "", core.Invalid("language must be python, javascript or typescript")
}

func eventToProto(ev Event) *agentboxv1.ExecEvent {
	switch {
	case ev.Exit != nil:
		return &agentboxv1.ExecEvent{Event: &agentboxv1.ExecEvent_Exit{Exit: &agentboxv1.ExecExit{
			ExitCode: int32(ev.Exit.Code), //nolint:gosec // an exit code fits
			Error:    ev.Exit.Error,
			Duration: durationpb.New(ev.Exit.Duration),
		}}}
	case ev.Stderr != "":
		return &agentboxv1.ExecEvent{Event: &agentboxv1.ExecEvent_Stderr{Stderr: ev.Stderr}}
	}

	return &agentboxv1.ExecEvent{Event: &agentboxv1.ExecEvent_Stdout{Stdout: ev.Stdout}}
}

func fileFromProto(f *agentboxv1.File) File {
	if _, ok := f.GetContent().(*agentboxv1.File_Data); ok {
		return File{Path: f.GetPath(), Data: f.GetData(), Binary: true}
	}

	return File{Path: f.GetPath(), Text: f.GetText()}
}

func fileToProto(f File) *agentboxv1.File {
	if f.Binary {
		return &agentboxv1.File{Path: f.Path, Content: &agentboxv1.File_Data{Data: f.Data}}
	}

	return &agentboxv1.File{Path: f.Path, Content: &agentboxv1.File_Text{Text: f.Text}}
}
