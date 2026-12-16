package agent

import (
	"context"

	"github.com/ti/common-go/grpcmux"
	"google.golang.org/grpc"

	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// GRPCHandler is the transport of agentbox.v1.AgentService. It converts
// between protobuf and the Service's types; everything else is the
// Service's. Errors are *core.Error, which carry their own gRPC status.
type GRPCHandler struct {
	agentboxv1.UnimplementedAgentServiceServer

	svc *Service
}

var _ agentboxv1.AgentServiceServer = (*GRPCHandler)(nil)

// Register serves AgentService on gs over native gRPC and over Connect,
// gRPC-Web and gRPC on the HTTP port (the REST routes come from the
// google.api.http annotations). The token middleware that puts the principal
// in the context is applied by the caller.
func Register(gs *grpcmux.Server, svc *Service) {
	h := &GRPCHandler{svc: svc}
	agentboxv1.RegisterAgentServiceServer(gs, h)
	agentboxv1connect.RegisterAgentServiceHandler(gs.ConnectServer(), connectHandler{h})
}

// ListAgents implements AgentService: the agents the caller may invoke.
func (h *GRPCHandler) ListAgents(
	ctx context.Context, _ *agentboxv1.ListAgentsRequest,
) (*agentboxv1.ListAgentsResponse, error) {
	infos, err := h.svc.List(ctx)
	if err != nil {
		return nil, err
	}

	resp := &agentboxv1.ListAgentsResponse{Agents: make([]*agentboxv1.Agent, 0, len(infos))}
	for _, in := range infos {
		resp.Agents = append(resp.Agents, &agentboxv1.Agent{Name: in.Name, Description: in.Description})
	}

	return resp, nil
}

// EndConversation implements AgentService: the caller's conversation ends.
func (h *GRPCHandler) EndConversation(
	ctx context.Context, req *agentboxv1.EndConversationRequest,
) (*agentboxv1.EndConversationResponse, error) {
	stopped, err := h.svc.End(ctx, req.GetName(), req.GetConversation())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.EndConversationResponse{SessionStopped: stopped}, nil
}

// InvokeAgent implements AgentService over native gRPC.
func (h *GRPCHandler) InvokeAgent(
	req *agentboxv1.InvokeAgentRequest, stream grpc.ServerStreamingServer[agentboxv1.InvokeAgentResponse],
) error {
	return h.invoke(stream.Context(), req, stream.Send)
}

// connectHandler adapts GRPCHandler to connect-go's generated interface,
// which differs from the gRPC one only in the signature of the streaming
// method.
type connectHandler struct {
	*GRPCHandler
}

var _ agentboxv1connect.AgentServiceHandler = connectHandler{}

// InvokeAgent implements AgentService for Connect and gRPC-Web.
func (h connectHandler) InvokeAgent(
	ctx context.Context, req *agentboxv1.InvokeAgentRequest, stream agentboxv1connect.AgentServiceInvokeAgentServerStream,
) error {
	return h.invoke(ctx, req, stream.Send)
}

// invoke relays the events of one invocation. A failure before the harness
// is reached ends the call with its status. A failure after that is reported
// in the done event, and the stream then ends normally: the client already
// holds the conversation handle and part of the answer.
func (h *GRPCHandler) invoke(
	ctx context.Context, req *agentboxv1.InvokeAgentRequest, send func(*agentboxv1.InvokeAgentResponse) error,
) error {
	// When the client is gone, stop the harness call too.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		sendErr error
		done    bool
	)

	err := h.svc.Invoke(ctx, req.GetName(), req.GetMessage(), req.GetConversation(), func(ev Event) {
		if sendErr != nil {
			return
		}

		var msg *agentboxv1.InvokeAgentResponse

		switch ev.Kind {
		case EventConversation:
			msg = &agentboxv1.InvokeAgentResponse{Event: &agentboxv1.InvokeAgentResponse_Conversation{
				Conversation: ev.Conversation,
			}}
		case EventText:
			msg = &agentboxv1.InvokeAgentResponse{Event: &agentboxv1.InvokeAgentResponse_Text{Text: ev.Text}}
		case EventDone:
			done = true
			msg = &agentboxv1.InvokeAgentResponse{Event: &agentboxv1.InvokeAgentResponse_Done{
				Done: &agentboxv1.InvokeAgentDone{StopReason: ev.StopReason, Error: ev.Error},
			}}
		default:
			return
		}

		sendErr = send(msg)
		if sendErr != nil {
			cancel()
		}
	})

	switch {
	case sendErr != nil:
		return sendErr
	case done:
		return nil
	default:
		return err
	}
}
