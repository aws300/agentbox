// The client of agentbox's internal listener.

package view

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/aws300/agentbox/viewer/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// Protocols of the internal listener.
const (
	// ProtocolGRPC is gRPC over HTTP/2, which a grpc-go server and a Connect
	// handler both speak. The default.
	ProtocolGRPC = "grpc"
	// ProtocolConnect is the Connect protocol.
	ProtocolConnect = "connect"
)

const (
	// dialTimeout bounds connecting and the TLS handshake; the deadline of a
	// call is the request's.
	dialTimeout = 5 * time.Second
	// idleTimeout closes idle connections, so a rotated client certificate
	// is picked up without a restart.
	idleTimeout = 90 * time.Second
)

var (
	errURLScheme = errors.New("agentbox.url must be an https:// address: the internal listener is mutual TLS")
	errTLSFiles  = errors.New("agentbox.tls.certFile, keyFile and caFile are required when agentbox.url is set")
	errCAFile    = errors.New("agentbox.tls.caFile holds no PEM certificate")
	errProtocol  = errors.New("agentbox.protocol must be grpc or connect")
)

// Config is the `agentbox:` block of the configuration file: how the viewer
// reaches agentbox's internal listener (server.internal in agentbox's own
// configuration) and what agentbox is called in tokens.
type Config struct {
	// URL is the address of the internal listener, for example
	// https://agentbox-internal.agentbox.svc:8443. Empty: the view handlers
	// answer UNAVAILABLE.
	URL string `yaml:"url"`
	// Resource is agentbox's API identifier: the audience its access tokens
	// carry, which is agentbox's server.public_url unless its issuer entry
	// says otherwise. Required when dependencies.auth is set.
	Resource string `yaml:"resource"`
	// Protocol is grpc (the default) or connect.
	Protocol string `yaml:"protocol"`
	// TLS is the viewer's client certificate and the CA of the listener.
	TLS TLSConfig `yaml:"tls"`
}

// TLSConfig names the PEM files of the mutual TLS connection.
type TLSConfig struct {
	// CertFile and KeyFile are the viewer's client certificate, the one
	// agentbox's server.internal.client_ca_file (and allowed_client_names)
	// admits. They are read again for every new connection, so a rotated
	// certificate needs no restart.
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
	// CAFile is the CA that signed the listener's server certificate. It is
	// read once, at startup.
	CAFile string `yaml:"caFile"`
	// ServerName overrides the name the server certificate is verified
	// against. Empty: the host of URL.
	ServerName string `yaml:"serverName"`
}

// NewClient returns the client of agentbox.v1.ViewService for cfg, or nil
// when cfg.URL is empty. It reads the certificate files, so a configuration
// that cannot work fails at startup and not on the first view.
//
//nolint:ireturn // the generated client is an interface
func NewClient(cfg Config) (agentboxv1connect.ViewServiceClient, error) {
	if cfg.URL == "" {
		return nil, nil //nolint:nilnil // not configured: the handlers answer UNAVAILABLE
	}

	base, err := url.Parse(cfg.URL)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return nil, errURLScheme
	}

	var protocol []connecthttp.Option

	switch cfg.Protocol {
	case "", ProtocolGRPC:
		protocol = append(protocol, connecthttp.WithGRPC())
	case ProtocolConnect:
	default:
		return nil, fmt.Errorf("%w: got %q", errProtocol, cfg.Protocol)
	}

	tlsConfig, err := newTLSConfig(cfg.TLS)
	if err != nil {
		return nil, err
	}

	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:     tlsConfig,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: dialTimeout,
			IdleConnTimeout:     idleTimeout,
			// The answer of RedeemLiveView is a bearer capability. It is
			// never routed through a proxy taken from the environment.
			Proxy: nil,
		},
		// A redirect would carry the user's token to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	transport := connecthttp.NewTransport(httpClient, cfg.URL, protocol...)

	return agentboxv1connect.NewViewServiceClient(connect.NewClient(transport)), nil
}

// newTLSConfig builds the mutual TLS configuration: the listener is verified
// against the configured CA only (never the system roots), and the client
// certificate is loaded per handshake.
func newTLSConfig(cfg TLSConfig) (*tls.Config, error) {
	if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.CAFile == "" {
		return nil, errTLSFiles
	}

	caPEM, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("agentbox.tls.caFile: %w", err)
	}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errCAFile
	}

	// Fail at startup on a pair that cannot be loaded.
	_, err = tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("agentbox.tls.certFile/keyFile: %w", err)
	}

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
		ServerName: cfg.ServerName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			pair, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("load client certificate: %w", err)
			}

			return &pair, nil
		},
	}, nil
}
