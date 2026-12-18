package app_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/config"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// The end-to-end test runs the server exactly as cmd/server builds it, against
// a local authorization server, and drives it over the network: REST, Connect
// and MCP with real signed tokens. It covers the acceptance points of
// docs/architecture.zh.md §12 item 19 that need no AWS; with AGENTBOX_LIVE=1
// it also creates a real "code" box (ambient AWS credentials, AWS_REGION).

const policy = `
permit (principal, action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
        resource == Environment::"code");
permit (principal, action == Action::"search:query", resource);
`

// issuer is a local authorization server: a discovery document, a key set and
// a signer.
type issuer struct {
	*httptest.Server

	signer jose.Signer
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	is := &issuer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": is.URL, "jwks_uri": is.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"},
		}})
	})

	is.Server = httptest.NewServer(mux)
	t.Cleanup(is.Close)

	is.signer, err = jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}

	return is
}

// token signs a delegated access token for subject sub with the given scope.
func (is *issuer) token(t *testing.T, audience, sub, scope string) string {
	t.Helper()

	now := time.Now()

	raw, err := jwt.Signed(is.signer).Claims(map[string]any{
		"iss":        is.URL,
		"aud":        audience,
		"sub":        sub,
		"act":        map[string]any{"kind": "agent", "sub": "agent-1"},
		"scope":      scope,
		"project_id": "team-a",
		"iat":        now.Unix(),
		"exp":        now.Add(5 * time.Minute).Unix(),
		"jti":        fmt.Sprintf("%s-%d", sub, now.UnixNano()),
	}).Serialize()
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

// userToken signs an access token of a person calling for themself.
func (is *issuer) userToken(t *testing.T, audience, sub, scope string) string {
	t.Helper()

	now := time.Now()

	raw, err := jwt.Signed(is.signer).Claims(map[string]any{
		"iss": is.URL, "aud": audience, "sub": sub, "scope": scope, "project_id": "team-a",
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "jti": fmt.Sprintf("u-%s-%d", sub, now.UnixNano()),
	}).Serialize()
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func freeAddr(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = ln.Close() }()

	return ln.Addr().String()
}

// pki is a throwaway CA with a server and a client certificate, as files.
type pki struct {
	dir  string
	pool *x509.CertPool
}

func newPKI(t *testing.T) *pki {
	t.Helper()

	p := &pki{dir: t.TempDir(), pool: x509.NewCertPool()}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}

	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	caCert, _ := x509.ParseCertificate(caDER)
	p.pool.AddCert(caCert)
	p.write(t, "ca.crt", "CERTIFICATE", caDER)

	for i, name := range []string{"server", "viewer"} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}

		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(int64(i) + 2), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
			DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}

		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}

		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}

		p.write(t, name+".crt", "CERTIFICATE", der)
		p.write(t, name+".key", "EC PRIVATE KEY", keyDER)
	}

	return p
}

func (p *pki) write(t *testing.T, name, kind string, der []byte) {
	t.Helper()

	err := os.WriteFile(p.path(name), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func (p *pki) path(name string) string { return filepath.Join(p.dir, name) }

// viewClient is what the view page's backend uses: mutual TLS when withCert,
// gRPC or Connect, and the signed-in user's access token.
func (p *pki) viewClient(t *testing.T, addr, token string, withCert, grpc bool) agentboxv1connect.ViewServiceClient {
	t.Helper()

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: p.pool}

	if withCert {
		pair, err := tls.LoadX509KeyPair(p.path("viewer.crt"), p.path("viewer.key"))
		if err != nil {
			t.Fatal(err)
		}

		tlsConfig.Certificates = []tls.Certificate{pair}
	}

	var opts []connecthttp.Option
	if grpc {
		opts = append(opts, connecthttp.WithGRPC())
	}

	client := &http.Client{Transport: bearerOver{token: token, next: &http.Transport{
		TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true,
	}}}

	return agentboxv1connect.NewViewServiceClient(
		connect.NewClient(connecthttp.NewTransport(client, "https://"+addr, opts...)))
}

type bearerOver struct {
	token string
	next  http.RoundTripper
}

func (b bearerOver) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}

	return b.next.RoundTrip(r)
}

// start runs the server and returns its base URL and the address of its
// internal listener.
func start(t *testing.T, is *issuer, certs *pki) (string, string) {
	t.Helper()

	internalAddr := freeAddr(t)

	httpAddr := freeAddr(t)
	base := "http://" + strings.Replace(httpAddr, "127.0.0.1", "localhost", 1)

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}

	ab, err := config.Parse(fmt.Appendf(nil, `
server:
  public_url: %q
  internal:
    addr: %q
    cert_file: %q
    key_file: %q
    client_ca_file: %q
    allowed_client_names: [viewer]
issuers:
  - name: local
    issuer: %q
    discovery: %q
    algorithms: [ES256]
    max_token_ttl: 1h
    access_token: {typ: [at+jwt], absent: [at_hash, cnf.jkt]}
    partition: [project_id]
    owner: {subject: sub, actor: act.sub}
    principal_kinds:
      user: {absent: [act]}
      delegated: {equals: {act.kind: agent}, required: [act.sub]}
    aws_tags: {Project: project_id}
policy: {inline: %q}
relay: {dev_key: true, algorithm: RS256}
aws: {region: %q, credential_mode: ambient}
environments:
  - {name: code, backend: code_interpreter, version: "1", max_session_ttl: 15m}
search: {enabled: true}
quotas: {max_boxes: 5}
`, base, internalAddr, certs.path("server.crt"), certs.path("server.key"), certs.path("ca.crt"),
		is.URL, is.URL+"/.well-known/openid-configuration", policy, region))
	if err != nil {
		t.Fatal(err)
	}

	cfg := app.DefaultConfig()

	gs, err := app.New(context.Background(), &cfg, ab,
		grpcmux.WithHTTPAddr(httpAddr), grpcmux.WithGrpcAddr(freeAddr(t)), grpcmux.WithMetricsAddr(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = gs.Run() }()

	for range 100 {
		res, err := http.Get(base + "/healthz") //nolint:noctx // a probe in a test
		if err == nil {
			_ = res.Body.Close()

			if res.StatusCode == http.StatusOK {
				return base, internalAddr
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal("the server did not become healthy")

	return "", ""
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func call(t *testing.T, method, url, token, body string) reply {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), method, url, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	raw, _ := io.ReadAll(res.Body)

	return reply{status: res.StatusCode, header: res.Header, body: raw}
}

// bearer adds the access token to every request of an MCP client.
type bearer struct {
	token string
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)

	return http.DefaultTransport.RoundTrip(r)
}

func mcpSession(t *testing.T, base, token string) *sdk.ClientSession {
	t.Helper()

	client := sdk.NewClient(&sdk.Implementation{Name: "agentbox-e2e", Version: "1"}, nil)

	session, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   base + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: token}},
	}, nil)
	if err != nil {
		t.Fatalf("MCP connect: %v", err)
	}

	t.Cleanup(func() { _ = session.Close() })

	return session
}

func toolNames(t *testing.T, s *sdk.ClientSession) map[string]bool {
	t.Helper()

	list, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}

	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
	}

	return names
}

func TestEndToEnd(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	is := newIssuer(t)
	certs := newPKI(t)
	base, internalAddr := start(t, is, certs)

	alice := is.token(t, base, "alice", "box:use")
	bob := is.token(t, base, "bob", "box:use search:use")
	noScope := is.token(t, base, "alice", "search:use")

	t.Run("no token is 401 with the protected resource challenge", func(t *testing.T) {
		for _, r := range []reply{
			call(t, http.MethodGet, base+"/v1/boxes", "", ""),
			call(t, http.MethodPost, base+"/agentbox.v1.BoxService/ListBoxes", "", "{}"),
			call(t, http.MethodPost, base+"/mcp", "", "{}"),
		} {
			if r.status != http.StatusUnauthorized ||
				!strings.Contains(r.header.Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource") {
				t.Errorf("status %d, WWW-Authenticate %q", r.status, r.header.Get("WWW-Authenticate"))
			}
		}
	})

	t.Run("a token in the query string is not an identity", func(t *testing.T) {
		r := call(t, http.MethodGet, base+"/v1/boxes?access_token="+alice, "", "")
		if r.status != http.StatusUnauthorized {
			t.Errorf("status %d: %s", r.status, r.body)
		}
	})

	t.Run("a token for another audience is 401", func(t *testing.T) {
		r := call(t, http.MethodGet, base+"/v1/boxes", is.token(t, "https://other.example", "alice", "box:use"), "")
		if r.status != http.StatusUnauthorized {
			t.Errorf("status %d: %s", r.status, r.body)
		}
	})

	t.Run("public metadata", func(t *testing.T) {
		for _, path := range []string{
			"/.well-known/oauth-protected-resource", "/relay/.well-known/openid-configuration", "/relay/jwks.json",
		} {
			r := call(t, http.MethodGet, base+path, "", "")
			if r.status != http.StatusOK || !json.Valid(r.body) {
				t.Errorf("%s: status %d: %s", path, r.status, r.body)
			}
		}
	})

	t.Run("a valid token lists its own boxes", func(t *testing.T) {
		r := call(t, http.MethodGet, base+"/v1/boxes", alice, "")
		if r.status != http.StatusOK {
			t.Errorf("status %d: %s", r.status, r.body)
		}
	})

	t.Run("a missing scope is 403 before anything else", func(t *testing.T) {
		r := call(t, http.MethodPost, base+"/v1/boxes", noScope, `{"environment":"code"}`)
		if r.status != http.StatusForbidden {
			t.Errorf("status %d: %s", r.status, r.body)
		}
	})

	t.Run("a policy denial is 403", func(t *testing.T) {
		// box:port needs box:use, which alice has, but no policy permits it.
		r := call(t, http.MethodPost, base+"/v1/boxes/0123456789abcdef0123456789abcdef:ticket", alice,
			`{"purpose":"BOX_TICKET_PURPOSE_PORT","port":8080}`)
		if r.status != http.StatusForbidden && r.status != http.StatusNotFound {
			t.Errorf("status %d: %s", r.status, r.body)
		}
	})

	t.Run("an unknown box is 404", func(t *testing.T) {
		r := call(t, http.MethodGet, base+"/v1/boxes/0123456789abcdef0123456789abcdef", alice, "")
		if r.status != http.StatusNotFound {
			t.Errorf("status %d: %s", r.status, r.body)
		}
	})

	t.Run("ending a conversation is routed to the agent service", func(t *testing.T) {
		// No agent is configured here: the answer must be the service's
		// own "agent not found", not a missing route or a method error.
		r := call(t, http.MethodPost,
			base+"/v1/agents/helper/conversations/0123456789abcdef0123456789abcdef:end", alice, "{}")
		if r.status != http.StatusNotFound || !strings.Contains(string(r.body), "agent not found") {
			t.Errorf("status %d: %s", r.status, r.body)
		}

		r = call(t, http.MethodPost,
			base+"/v1/agents/helper/conversations/0123456789abcdef0123456789abcdef:end", "", "{}")
		if r.status != http.StatusUnauthorized {
			t.Errorf("without a token: status %d: %s", r.status, r.body)
		}
	})

	t.Run("MCP lists tools by scope and policy", func(t *testing.T) {
		a := toolNames(t, mcpSession(t, base, alice))
		if !a["box_create"] || !a["box_execute_code"] || a["web_search"] || a["browser_start"] {
			t.Errorf("alice (box:use): %v", a)
		}

		b := toolNames(t, mcpSession(t, base, bob))
		if !b["box_create"] || !b["web_search"] {
			t.Errorf("bob (box:use search:use): %v", b)
		}

		n := toolNames(t, mcpSession(t, base, noScope))
		if n["box_create"] || !n["web_search"] {
			t.Errorf("search:use only: %v", n)
		}
	})

	t.Run("MCP refuses a tool that was not listed", func(t *testing.T) {
		s := mcpSession(t, base, noScope)

		res, err := s.CallTool(context.Background(), &sdk.CallToolParams{
			Name: "box_create", Arguments: map[string]any{"environment": "code"},
		})
		if err == nil && !res.IsError {
			t.Errorf("a tool outside the token's scope ran: %+v", res)
		}
	})

	t.Run("the internal listener needs a client certificate and the user's token", func(t *testing.T) {
		ctx := context.Background()
		req := &agentboxv1.GetLiveViewRequestRequest{Ref: "0123456789abcdef0123456789abcdef"}
		user := is.userToken(t, base, "alice", "browser:view")

		// Mutual TLS and a verified user: the call reaches the service,
		// which does not know the reference. Over gRPC and over Connect.
		for _, grpc := range []bool{true, false} {
			_, err := certs.viewClient(t, internalAddr, user, true, grpc).GetLiveViewRequest(ctx, req)
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("grpc=%v: want NotFound, got %v", grpc, err)
			}
		}

		_, err := certs.viewClient(t, internalAddr, "", true, false).GetLiveViewRequest(ctx, req)
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("no token: want Unauthenticated, got %v", err)
		}

		_, err = certs.viewClient(t, internalAddr, user, false, false).GetLiveViewRequest(ctx, req)
		if err == nil || connect.CodeOf(err) == connect.CodeNotFound {
			t.Errorf("no client certificate: the call must not reach the service, got %v", err)
		}

		// The public listener does not serve ViewService at all.
		r := call(t, http.MethodPost, base+"/agentbox.v1.ViewService/GetLiveViewRequest", user, `{"ref":"x"}`)
		if r.status == http.StatusOK || bytes.Contains(r.body, []byte("live")) {
			t.Errorf("ViewService on the public listener: status %d: %s", r.status, r.body)
		}

		// The heartbeat of the view page is served here under the same rules.
		beat := &agentboxv1.HeartbeatRequest{ControlHandle: "0123456789abcdef0123456789abcdef"}

		for _, grpc := range []bool{true, false} {
			_, err = certs.viewClient(t, internalAddr, user, true, grpc).Heartbeat(ctx, beat)
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("heartbeat, grpc=%v: want NotFound, got %v", grpc, err)
			}
		}

		_, err = certs.viewClient(t, internalAddr, user, true, false).Heartbeat(ctx, &agentboxv1.HeartbeatRequest{})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("heartbeat without a handle: want InvalidArgument, got %v", err)
		}

		_, err = certs.viewClient(t, internalAddr, "", true, false).Heartbeat(ctx, beat)
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("heartbeat without a token: want Unauthenticated, got %v", err)
		}

		_, err = certs.viewClient(t, internalAddr, user, false, false).Heartbeat(ctx, beat)
		if err == nil || connect.CodeOf(err) == connect.CodeNotFound {
			t.Errorf("heartbeat without a client certificate must not reach the service, got %v", err)
		}

		r = call(t, http.MethodPost, base+"/agentbox.v1.ViewService/Heartbeat", user, `{"controlHandle":"x"}`)
		if r.status == http.StatusOK {
			t.Errorf("Heartbeat on the public listener: status %d: %s", r.status, r.body)
		}
	})

	t.Run("live: a named code box", func(t *testing.T) {
		if os.Getenv("AGENTBOX_LIVE") != "1" {
			t.Skip("set AGENTBOX_LIVE=1 to create a real Code Interpreter session")
		}

		live(t, base, alice, bob)
	})
}

// live covers the first-phase acceptance on real AWS: a named creation is
// idempotent, code runs through MCP, another principal cannot reach the box.
func live(t *testing.T, base, alice, bob string) {
	t.Helper()

	name := fmt.Sprintf("e2e-%d", time.Now().Unix())
	body := fmt.Sprintf(`{"environment":"code","name":%q}`, name)

	first := call(t, http.MethodPost, base+"/v1/boxes", alice, body)
	if first.status != http.StatusOK {
		t.Fatalf("create: status %d: %s", first.status, first.body)
	}

	var created struct {
		Box struct {
			BoxID string `json:"boxId"`
			State string `json:"state"`
		} `json:"box"`
	}

	err := json.Unmarshal(first.body, &created)
	if err != nil || created.Box.BoxID == "" {
		t.Fatalf("create: %s", first.body)
	}

	id := created.Box.BoxID

	t.Cleanup(func() {
		r := call(t, http.MethodPost, base+"/v1/boxes/"+id+":stop", alice, "{}")
		if r.status != http.StatusOK {
			t.Errorf("stop: status %d: %s", r.status, r.body)
		}
	})

	again := call(t, http.MethodPost, base+"/v1/boxes", alice, body)
	if again.status != http.StatusOK || !bytes.Contains(again.body, []byte(id)) {
		t.Errorf("the same name must return the same box: status %d: %s", again.status, again.body)
	}

	other := call(t, http.MethodPost, base+"/v1/boxes", alice, fmt.Sprintf(`{"environment":"code","name":%q,"idleTimeout":"60s"}`, name))
	if other.status != http.StatusConflict {
		t.Errorf("the same name with other parameters must be 409: status %d: %s", other.status, other.body)
	}

	for _, r := range []reply{
		call(t, http.MethodGet, base+"/v1/boxes/"+id, bob, ""),
		call(t, http.MethodPost, base+"/v1/boxes/"+id+":stop", bob, "{}"),
	} {
		if r.status != http.StatusNotFound {
			t.Errorf("another principal must get 404: status %d: %s", r.status, r.body)
		}
	}

	res, err := mcpSession(t, base, alice).CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "box_execute_code",
		Arguments: map[string]any{"box_id": id, "language": "python", "code": "print(6 * 7)"},
	})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("box_execute_code: %v %+v", err, res)
	}

	text, ok := res.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(text.Text, "42") || !strings.Contains(text.Text, "UNTRUSTED") {
		t.Errorf("box_execute_code: %+v", res.Content[0])
	}

	stream := call(t, http.MethodPost, base+"/v1/boxes/"+id+":executeCommand", alice, `{"command":"echo hello-$((40+2))"}`)
	if stream.status != http.StatusOK || !bytes.Contains(stream.body, []byte("hello-42")) {
		t.Errorf("executeCommand over REST: status %d: %s", stream.status, stream.body)
	}
}
