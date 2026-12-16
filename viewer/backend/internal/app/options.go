package app

import (
	"github.com/ti/common-go/dependencies/oidc"
	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/viewer/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// Option adjusts New. The options exist for tests: a deployment is described
// by the configuration file alone.
type Option func(*settings)

type settings struct {
	server   []grpcmux.Option
	verifier []oidc.Option
	client   agentboxv1connect.ViewServiceClient
}

func newSettings(opts []Option) settings {
	var s settings
	for _, opt := range opts {
		opt(&s)
	}

	return s
}

// WithServerOptions appends grpcmux options, applied after the built-in ones.
func WithServerOptions(opts ...grpcmux.Option) Option {
	return func(s *settings) { s.server = append(s.server, opts...) }
}

// WithVerifierOptions configures the session verifier, for example with the
// keys of an issuer that has no JWKS endpoint.
func WithVerifierOptions(opts ...oidc.Option) Option {
	return func(s *settings) { s.verifier = append(s.verifier, opts...) }
}

// WithViewClient replaces the client of agentbox's internal listener that New
// would build from the configuration.
func WithViewClient(client agentboxv1connect.ViewServiceClient) Option {
	return func(s *settings) { s.client = client }
}
