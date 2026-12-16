package search

import (
	"context"

	"github.com/ti/common-go/grpcmux"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// Handler is the transport of agentbox.v1.SearchService. It converts
// between protobuf and Request/Result; everything else is the Service's.
// Errors are *core.Error, which carry their own gRPC status.
type Handler struct {
	agentboxv1.UnimplementedSearchServiceServer

	svc *Service
}

var (
	_ agentboxv1.SearchServiceServer         = (*Handler)(nil)
	_ agentboxv1connect.SearchServiceHandler = (*Handler)(nil)
)

// Register serves SearchService on gs over native gRPC and over Connect,
// gRPC-Web and gRPC on the HTTP port (REST POST /v1/search comes from the
// google.api.http annotation). The token middleware that puts the principal
// in the context is applied by the caller.
func Register(gs *grpcmux.Server, svc *Service) {
	h := &Handler{svc: svc}
	agentboxv1.RegisterSearchServiceServer(gs, h)
	agentboxv1connect.RegisterSearchServiceHandler(gs.ConnectServer(), h)
}

// Search implements SearchService.
func (h *Handler) Search(ctx context.Context, req *agentboxv1.SearchRequest) (*agentboxv1.SearchResponse, error) {
	in := Request{
		Query:          req.GetQuery(),
		MaxResults:     int(req.GetMaxResults()),
		IncludeDomains: req.GetIncludeDomains(),
		ExcludeDomains: req.GetExcludeDomains(),
		Country:        req.GetCountry(),
	}

	if req.GetPublishedAfter() != nil {
		in.PublishedAfter = req.GetPublishedAfter().AsTime()
	}

	if req.GetPublishedBefore() != nil {
		in.PublishedBefore = req.GetPublishedBefore().AsTime()
	}

	results, err := h.svc.Search(ctx, in)
	if err != nil {
		return nil, err
	}

	resp := &agentboxv1.SearchResponse{Results: make([]*agentboxv1.SearchResult, 0, len(results))}

	for _, r := range results {
		pr := &agentboxv1.SearchResult{Title: r.Title, Url: r.URL, Text: r.Text}
		if !r.PublishedAt.IsZero() {
			pr.PublishTime = timestamppb.New(r.PublishedAt)
		}

		resp.Results = append(resp.Results, pr)
	}

	return resp, nil
}
