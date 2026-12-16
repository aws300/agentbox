package toolset

import (
	"context"

	"github.com/ti/common-go/grpcmux"

	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// GRPCHandler is the transport of agentbox.v1.ToolsetService. Errors are
// *core.Error, which carry their own gRPC status.
type GRPCHandler struct {
	agentboxv1.UnimplementedToolsetServiceServer

	svc *Service
}

var (
	_ agentboxv1.ToolsetServiceServer         = (*GRPCHandler)(nil)
	_ agentboxv1connect.ToolsetServiceHandler = (*GRPCHandler)(nil)
)

// Register serves ToolsetService on gs over native gRPC and over Connect,
// gRPC-Web and gRPC on the HTTP port (REST GET /v1/toolsets comes from the
// google.api.http annotation). The token middleware that puts the principal
// in the context is applied by the caller.
func Register(gs *grpcmux.Server, svc *Service) {
	h := &GRPCHandler{svc: svc}
	agentboxv1.RegisterToolsetServiceServer(gs, h)
	agentboxv1connect.RegisterToolsetServiceHandler(gs.ConnectServer(), h)
}

// ListToolsets implements ToolsetService: the toolsets the caller may use.
func (h *GRPCHandler) ListToolsets(
	ctx context.Context, _ *agentboxv1.ListToolsetsRequest,
) (*agentboxv1.ListToolsetsResponse, error) {
	infos, err := h.svc.List(ctx)
	if err != nil {
		return nil, err
	}

	resp := &agentboxv1.ListToolsetsResponse{Toolsets: make([]*agentboxv1.Toolset, 0, len(infos))}
	for _, in := range infos {
		resp.Toolsets = append(resp.Toolsets, &agentboxv1.Toolset{
			Name:        in.Name,
			Description: in.Description,
			McpPath:     in.MCPPath,
		})
	}

	return resp, nil
}
