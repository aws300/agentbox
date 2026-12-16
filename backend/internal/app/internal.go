package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/ti/common-go/graceful"
	"github.com/ti/common-go/log"
	"google.golang.org/protobuf/proto"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/identity"
	"github.com/aws300/agentbox/backend/internal/tools/browser"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

const (
	internalReadHeaderTimeout = 10 * time.Second
	internalShutdownTimeout   = 10 * time.Second
)

var errNoClientCA = errors.New("client_ca_file holds no certificate")

// startInternal serves agentbox.v1.ViewService on the internal listener: the
// only API that returns a Live View address (docs/architecture.zh.md §6.2).
//
// Two things must both hold for a call: the connection presents a client
// certificate of the configured CA (the view page's backend), and the request
// carries the access token of the signed-in user, verified like any other.
// The listener is not part of the public server, so no public route can reach
// it, and nothing here logs a response.
func startInternal(
	ctx context.Context, ab *config.Config, v *identity.Verifier, browsers *browser.Service,
) error {
	in := ab.Server.Internal
	if in.Addr == "" {
		return nil
	}

	pem, err := os.ReadFile(in.ClientCAFile)
	if err != nil {
		return fmt.Errorf("client_ca_file: %w", err)
	}

	clients := x509.NewCertPool()
	if !clients.AppendCertsFromPEM(pem) {
		return errNoClientCA
	}

	rpc := connect.NewServer()
	agentboxv1connect.RegisterViewServiceHandler(rpc, viewErrors{browser.ViewServer(browsers)})

	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)

	srv := &http.Server{
		Handler:           allowedClients(in.AllowedClientNames, v.Middleware(mux)),
		ReadHeaderTimeout: internalReadHeaderTimeout,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			ClientAuth: tls.RequireAndVerifyClientCert,
			ClientCAs:  clients,
		},
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(ctx, "tcp", in.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", in.Addr, err)
	}

	go func() {
		err := srv.ServeTLS(ln, in.CertFile, in.KeyFile)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Action("InternalListener").Fatal(err.Error())
		}
	}()

	graceful.AddCloser(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, internalShutdownTimeout)
		defer cancel()

		return srv.Shutdown(ctx)
	})

	return nil
}

// allowedClients restricts callers to certificates whose common name or one
// of whose DNS names is listed. An empty list accepts any certificate of the
// CA.
func allowedClients(names []string, next http.Handler) http.Handler {
	if len(names) == 0 {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "client certificate required", http.StatusForbidden)

			return
		}

		cert := r.TLS.PeerCertificates[0]
		if !slices.Contains(names, cert.Subject.CommonName) &&
			!slices.ContainsFunc(cert.DNSNames, func(n string) bool { return slices.Contains(names, n) }) {
			http.Error(w, "client not allowed", http.StatusForbidden)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// viewErrors turns the service's errors into Connect errors: connect-go only
// sends a *connect.Error as is, and the public server's interceptor that does
// this conversion is not on this listener.
type viewErrors struct {
	next agentboxv1.ViewServiceServer
}

// checked validates a request against the constraints declared in the proto,
// as the public server's interceptor chain does for its services.
func checked(req proto.Message) error {
	err := protovalidate.Validate(req)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}

	return nil
}

func connectError(err error) error {
	if err == nil {
		return nil
	}

	e := core.AsError(err)

	return connect.NewError(connect.Code(e.GRPCStatus().Code()), e.Message)
}

// GetLiveViewRequest implements agentboxv1connect.ViewServiceHandler.
func (v viewErrors) GetLiveViewRequest(
	ctx context.Context, req *agentboxv1.GetLiveViewRequestRequest,
) (*agentboxv1.GetLiveViewRequestResponse, error) {
	err := checked(req)
	if err != nil {
		return nil, err
	}

	res, err := v.next.GetLiveViewRequest(ctx, req)

	return res, connectError(err)
}

// RedeemLiveView implements agentboxv1connect.ViewServiceHandler.
func (v viewErrors) RedeemLiveView(
	ctx context.Context, req *agentboxv1.RedeemLiveViewRequest,
) (*agentboxv1.RedeemLiveViewResponse, error) {
	err := checked(req)
	if err != nil {
		return nil, err
	}

	res, err := v.next.RedeemLiveView(ctx, req)

	return res, connectError(err)
}

// SetBrowserControl implements agentboxv1connect.ViewServiceHandler.
func (v viewErrors) SetBrowserControl(
	ctx context.Context, req *agentboxv1.SetBrowserControlRequest,
) (*agentboxv1.SetBrowserControlResponse, error) {
	err := checked(req)
	if err != nil {
		return nil, err
	}

	res, err := v.next.SetBrowserControl(ctx, req)

	return res, connectError(err)
}

// Heartbeat implements agentboxv1connect.ViewServiceHandler.
func (v viewErrors) Heartbeat(
	ctx context.Context, req *agentboxv1.HeartbeatRequest,
) (*agentboxv1.HeartbeatResponse, error) {
	err := checked(req)
	if err != nil {
		return nil, err
	}

	res, err := v.next.Heartbeat(ctx, req)

	return res, connectError(err)
}
