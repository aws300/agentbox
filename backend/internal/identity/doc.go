// Package identity verifies access tokens and maps their claims to a
// core.Principal (docs/architecture.zh.md §5.1 to §5.5).
//
// agentbox is a pure OAuth resource server: this package has no login flow,
// no user store and no token endpoint. Identity comes from a verified JWT and
// from nothing else: no request header, body field or URL parameter is read
// as identity, and a token is read before its signature is verified only to
// select the registered issuer whose keys verify it.
//
// # Wiring
//
//	v, err := identity.New(ctx, cfg, store)           // fails if an issuer's keys cannot be loaded
//	srv := grpcmux.NewServer(
//	    grpcmux.WithAuthFunc(v.AuthFunc()),            // gRPC, Connect, REST and Server.Handle routes
//	    grpcmux.WithoutQueryAccessToken(),             // a token in the URL is never accepted
//	    grpcmux.WithNoAuthPrefixes(identity.MetadataPath),
//	    grpcmux.WithPreHTTPMiddleWares(v.Challenge),   // WWW-Authenticate on every 401 of the HTTP port
//	)
//	srv.Handle(identity.MetadataPath, v.MetadataHandler())
//	srv.HandleWebSocket("/...", v.Middleware(wsHandler)) // grpcmux does not authenticate these
//
// Handlers then read the principal with core.MustPrincipal.
//
// # What never happens
//
// The raw token and the raw subject are never logged, never put in an error
// message and never stored: the token is identified by Principal.TokenID, a
// digest, and revocation keys are digests too.
package identity
