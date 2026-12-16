package app_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/ti/common-go/config"
	"github.com/ti/common-go/dependencies/oidc"
	"github.com/ti/common-go/graceful"
	"github.com/ti/common-go/grpcmux"
	"github.com/ti/common-go/log"
	"github.com/ti/common-go/tools/ratelimit"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/aws300/agentbox/viewer/backend/internal/app"
	"github.com/aws300/agentbox/viewer/backend/internal/server"
	"github.com/aws300/agentbox/viewer/backend/internal/view"
	agentboxv1 "github.com/aws300/agentbox/viewer/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/viewer/backend/pkg/pb/agentbox/v1/agentboxv1connect"
	viewerv1 "github.com/aws300/agentbox/viewer/backend/pkg/pb/viewer/v1"
)

const (
	issuerURL = "https://issuer.example.com"
	clientID  = "viewer-test-client"
	keyID     = "viewer-test-key"
	// resource is agentbox's API identifier: the audience of a session token.
	resource = "https://agentbox.example.com"
	// liveViewURL stands for the presigned address. The tests look for it
	// where it must be and where it must never be.
	liveViewURL = "https://dcv.example.com/live-view?X-Amz-Signature=secret-signature"
)

// ── the fake agentbox: ViewService behind mutual TLS ─────────────────────────

// fakeAgentbox is agentbox's internal listener: it requires a client
// certificate of its CA and records what it was called with.
type fakeAgentbox struct {
	agentboxv1connect.UnimplementedViewServiceHandler

	mu       sync.Mutex
	calls    []string // "<method> <authorization> <client certificate CN>"
	failWith *connect.Error

	url string
	tls view.TLSConfig
}

func (f *fakeAgentbox) record(ctx context.Context, method string) error {
	call, _ := connect.CallInfoForServerContext(ctx)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, method+" "+call.RequestHeader().Get("Authorization")+" "+
		call.RequestHeader().Get("X-Test-Client-Cn"))

	if f.failWith != nil {
		return f.failWith
	}

	return nil
}

func (f *fakeAgentbox) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.calls...)
}

func (f *fakeAgentbox) fail(err *connect.Error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.failWith = err
}

func (f *fakeAgentbox) GetLiveViewRequest(
	ctx context.Context, req *agentboxv1.GetLiveViewRequestRequest,
) (*agentboxv1.GetLiveViewRequestResponse, error) {
	if err := f.record(ctx, "GetLiveViewRequest:"+req.GetRef()); err != nil {
		return nil, err
	}

	return &agentboxv1.GetLiveViewRequestResponse{
		BrowserName: "checkout-test", Environment: "default",
		ExpireTime: timestamppb.New(time.Unix(1_800_000_000, 0)),
	}, nil
}

func (f *fakeAgentbox) RedeemLiveView(
	ctx context.Context, req *agentboxv1.RedeemLiveViewRequest,
) (*agentboxv1.RedeemLiveViewResponse, error) {
	if err := f.record(ctx, "RedeemLiveView:"+req.GetRef()); err != nil {
		return nil, err
	}

	return &agentboxv1.RedeemLiveViewResponse{
		LiveViewUrl: liveViewURL, ExpireTime: timestamppb.New(time.Unix(1_800_000_060, 0)),
		ViewportWidth: 1280, ViewportHeight: 720, ControlHandle: "handle-1",
	}, nil
}

func (f *fakeAgentbox) SetBrowserControl(
	ctx context.Context, req *agentboxv1.SetBrowserControlRequest,
) (*agentboxv1.SetBrowserControlResponse, error) {
	if err := f.record(ctx, "SetBrowserControl:"+req.GetControlHandle()+":"+req.GetControl().String()); err != nil {
		return nil, err
	}

	return &agentboxv1.SetBrowserControlResponse{Control: req.GetControl()}, nil
}

func (f *fakeAgentbox) Heartbeat(
	ctx context.Context, req *agentboxv1.HeartbeatRequest,
) (*agentboxv1.HeartbeatResponse, error) {
	if err := f.record(ctx, "Heartbeat:"+req.GetControlHandle()); err != nil {
		return nil, err
	}

	if req.GetControlHandle() == "handle-ended" {
		return &agentboxv1.HeartbeatResponse{Ended: true}, nil
	}

	return &agentboxv1.HeartbeatResponse{
		Control:    agentboxv1.ViewControl_VIEW_CONTROL_HUMAN,
		ExpireTime: timestamppb.New(time.Unix(1_800_003_600, 0)),
	}, nil
}

// newFakeAgentbox starts the listener and writes the files a viewer needs to
// call it: its client certificate and key, and the CA of the listener.
func newFakeAgentbox(t *testing.T) *fakeAgentbox {
	t.Helper()

	ca, caKey := newCertificate(t, "test-ca", nil, nil)
	serverCert, serverKey := newCertificate(t, "agentbox-internal", ca, caKey)
	clientCert, clientKey := newCertificate(t, "agentbox-viewer", ca, caKey)

	pool := x509.NewCertPool()
	pool.AddCert(ca)

	fake := &fakeAgentbox{}
	connectServer := connect.NewServer()
	agentboxv1connect.RegisterViewServiceHandler(connectServer, fake)

	rpcMux := http.NewServeMux()
	connecthttp.Mount(rpcMux, connectServer)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The handler sees the verified client certificate as a header.
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			r.Header.Set("X-Test-Client-Cn", r.TLS.PeerCertificates[0].Subject.CommonName)
		}
		rpcMux.ServeHTTP(w, r)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{serverCert.Raw}, PrivateKey: serverKey}},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	writePEM(t, filepath.Join(dir, "ca.crt"), "CERTIFICATE", ca.Raw)
	writePEM(t, filepath.Join(dir, "tls.crt"), "CERTIFICATE", clientCert.Raw)

	keyDER, err := x509.MarshalPKCS8PrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, filepath.Join(dir, "tls.key"), "PRIVATE KEY", keyDER)

	fake.url = srv.URL
	fake.tls = view.TLSConfig{
		CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key"),
		CAFile: filepath.Join(dir, "ca.crt"),
	}

	return fake
}

// newCertificate returns a certificate for 127.0.0.1 signed by parent, or a
// self-signed CA when parent is nil.
func newCertificate(
	t *testing.T, name string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey,
) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	signer, signerKey := template, key
	if parent == nil {
		template.IsCA = true
		template.BasicConstraintsValid = true
		template.KeyUsage |= x509.KeyUsageCertSign
	} else {
		signer, signerKey = parent, parentKey
	}

	der, err := x509.CreateCertificate(rand.Reader, template, signer, &key.PublicKey, signerKey)
	if err != nil {
		t.Fatal(err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return cert, key
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()

	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ── the fake authorization server ────────────────────────────────────────────

// issuer is a test authorization server: a token endpoint that answers every
// grant with the tokens set on it, and the key they are signed with.
type issuer struct {
	provider *oidc.Provider
	key      *rsa.PrivateKey

	mu     sync.Mutex
	answer oidc.Token
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	iss := &issuer{key: key}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		iss.mu.Lock()
		defer iss.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(iss.answer); err != nil {
			t.Errorf("encode token response: %v", err)
		}
	}))
	t.Cleanup(endpoint.Close)

	iss.provider = oidc.NewFromDiscovery(
		oidc.Config{Issuer: issuerURL, ClientID: clientID, Scope: oidc.DefaultScope, RPInitiatedLogout: true},
		oidc.Discovery{
			Issuer: issuerURL, TokenEndpoint: endpoint.URL,
			AuthorizationEndpoint: issuerURL + "/authorize", EndSessionEndpoint: issuerURL + "/logout",
		},
		oidc.WithKeys(iss.keys()),
	)

	return iss
}

func (i *issuer) keys() map[string]*rsa.PublicKey {
	return map[string]*rsa.PublicKey{keyID: &i.key.PublicKey}
}

// answerWith sets what the token endpoint returns.
func (i *issuer) answerWith(token oidc.Token) {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.answer = token
}

// token returns a signed access token for the subject and audience.
func (i *issuer) token(t *testing.T, sub, audience string) string {
	t.Helper()

	segment := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}

		return base64.RawURLEncoding.EncodeToString(raw)
	}
	signed := segment(map[string]string{"alg": "RS256", "typ": "at+jwt", "kid": keyID}) + "." + segment(map[string]any{
		"iss": issuerURL, "aud": audience, "sub": sub, "name": "Alice Example",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	digest := sha256.Sum256([]byte(signed))

	signature, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}

	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// ── the viewer backend under test ────────────────────────────────────────────

// backend is one running app: the real server, on free ports.
type backend struct {
	httpURL string
	grpc    *grpc.ClientConn
}

// start runs the app as cmd/server does, against the fake agentbox over real
// mutual TLS. A nil issuer is a viewer with no sign-in configured.
//
// Servers are started and stopped through common-go's process-wide graceful
// package, so tests that call start must not run in parallel.
func start(t *testing.T, iss *issuer, agentbox *fakeAgentbox) *backend {
	t.Helper()

	cfg := &app.Config{Apis: grpcmux.Config{HTTPAddr: freeAddr(t), GrpcAddr: freeAddr(t)}}
	cfg.Agentbox = view.Config{URL: agentbox.url, Resource: resource, TLS: agentbox.tls}

	opts := []app.Option{app.WithServerOptions(grpcmux.WithMetricsAddr(""))}
	if iss != nil {
		cfg.Dependencies.Auth = iss.provider
		opts = append(opts, app.WithVerifierOptions(oidc.WithKeys(iss.keys())))
	}

	cookies, err := server.NewCookieManagerFromEnv()
	if err != nil {
		t.Fatalf("cookie manager: %v", err)
	}

	gs, err := app.New(t.Context(), cfg, cookies, opts...)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- gs.Run() }()

	b := &backend{httpURL: "http://" + cfg.Apis.HTTPAddr}
	waitReady(t, b.httpURL+"/readyz")
	// Registered after the server is known to run: a graceful.Close() issued
	// before Run has begun would be lost.
	t.Cleanup(sync.OnceFunc(func() {
		graceful.Close()
		if err := <-done; err != nil {
			t.Errorf("server: %v", err)
		}
	}))

	conn, err := grpc.NewClient(cfg.Apis.GrpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	b.grpc = conn

	return b
}

func freeAddr(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	return l.Addr().String()
}

func waitReady(t *testing.T, url string) {
	t.Helper()

	for range 400 {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("%s never became ready", url)
}

// answer is what one HTTP call came to.
type answer struct {
	status int
	header http.Header
	body   string
}

// reason is the ErrorInfo reason of an error answer, or "".
func (a answer) reason() string {
	var parsed struct {
		Details []struct {
			Reason string `json:"reason"`
			Debug  struct {
				Reason string `json:"reason"`
			} `json:"debug"`
		} `json:"details"`
	}
	_ = json.Unmarshal([]byte(a.body), &parsed)
	for _, detail := range parsed.Details {
		if detail.Reason != "" {
			return detail.Reason
		}
		if detail.Debug.Reason != "" {
			return detail.Debug.Reason
		}
	}

	return ""
}

// call sends a Connect JSON (or REST) request, with headers as "Name: value".
func (b *backend) call(t *testing.T, method, path, body string, headers ...string) answer {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, b.httpURL+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, header := range headers {
		name, value, _ := strings.Cut(header, ": ")
		req.Header.Add(name, value)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)

	return answer{status: resp.StatusCode, header: resp.Header, body: string(raw)}
}

// signIn redeems a code through AuthService and returns the session as a
// Cookie header.
func (b *backend) signIn(t *testing.T) string {
	t.Helper()

	got := b.call(t, http.MethodPost, "/auth.v1.AuthService/Token", `{"grantType":"authorization_code","code":"c"}`)
	if got.status != http.StatusOK {
		t.Fatalf("Token: %d %s", got.status, got.body)
	}

	var pairs []string
	for _, line := range got.header.Values("Set-Cookie") {
		pair, _, _ := strings.Cut(line, ";")
		pairs = append(pairs, pair)

		for _, attribute := range []string{"HttpOnly", "SameSite=Strict", "Secure"} {
			if !strings.Contains(line, attribute) {
				t.Errorf("Set-Cookie %q lacks %s", line, attribute)
			}
		}
		if strings.Contains(line, "Domain=") {
			t.Errorf("Set-Cookie %q has a Domain: the session must be host-only", line)
		}
	}
	if len(pairs) != 2 {
		t.Fatalf("Token set %d cookies, want 2 (refresh and session)", len(pairs))
	}

	return "Cookie: " + strings.Join(pairs, "; ")
}

// ── tests ────────────────────────────────────────────────────────────────────

// The whole path: a sign-in sets a session, and with it the three view
// methods reach agentbox over mutual TLS carrying the user's own access token.
func TestViewsAreForwardedForACookieSession(t *testing.T) {
	agentbox := newFakeAgentbox(t)
	iss := newIssuer(t)
	accessToken := iss.token(t, "alice", resource)
	iss.answerWith(oidc.Token{
		TokenType: "Bearer", AccessToken: accessToken, RefreshToken: "refresh", IDToken: "id.token.value", ExpiresIn: 3600,
	})
	b := start(t, iss, agentbox)

	signedIn := b.call(t, http.MethodPost, "/auth.v1.AuthService/Token", `{"grantType":"authorization_code","code":"c"}`)
	for _, secret := range []string{accessToken, "refresh", "id.token.value"} {
		if strings.Contains(signedIn.body, secret) {
			t.Errorf("Token's body carries a token: %s", signedIn.body)
		}
	}
	if !strings.Contains(signedIn.body, `"sub":"alice"`) {
		t.Errorf("Token's body = %s, want the subject", signedIn.body)
	}

	session := b.signIn(t)

	who := b.call(t, http.MethodPost, "/auth.v1.AuthService/GetUserInfo", `{}`, session)
	if who.status != http.StatusOK || !strings.Contains(who.body, `"name":"Alice Example"`) {
		t.Errorf("GetUserInfo: %d %s", who.status, who.body)
	}

	pending := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/GetView", `{"ref":"ref-1"}`, session)
	if pending.status != http.StatusOK || !strings.Contains(pending.body, `"browserName":"checkout-test"`) ||
		!strings.Contains(pending.body, `"environment":"default"`) || !strings.Contains(pending.body, `"expireTime"`) {
		t.Errorf("GetView: %d %s", pending.status, pending.body)
	}

	confirmed := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/ConfirmView", `{"ref":"ref-1"}`, session)
	var view struct {
		LiveViewURL    string `json:"liveViewUrl"`
		ViewportWidth  int    `json:"viewportWidth"`
		ViewportHeight int    `json:"viewportHeight"`
		ControlHandle  string `json:"controlHandle"`
	}
	if err := json.Unmarshal([]byte(confirmed.body), &view); err != nil {
		t.Fatalf("ConfirmView: %d %s", confirmed.status, confirmed.body)
	}
	if view.LiveViewURL != liveViewURL || view.ViewportWidth != 1280 || view.ViewportHeight != 720 ||
		view.ControlHandle != "handle-1" {
		t.Errorf("ConfirmView = %+v", view)
	}

	taken := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/SetControl",
		`{"controlHandle":"handle-1","control":"CONTROL_HUMAN"}`, session)
	if taken.status != http.StatusOK || !strings.Contains(taken.body, `"control":"CONTROL_HUMAN"`) {
		t.Errorf("SetControl: %d %s", taken.status, taken.body)
	}

	beat := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/Heartbeat", `{"controlHandle":"handle-1"}`, session)
	if beat.status != http.StatusOK || !strings.Contains(beat.body, `"control":"CONTROL_HUMAN"`) ||
		!strings.Contains(beat.body, `"expireTime"`) || strings.Contains(beat.body, `"ended":true`) {
		t.Errorf("Heartbeat: %d %s", beat.status, beat.body)
	}

	over := b.call(t, http.MethodPost, "/v1/views:heartbeat", `{"controlHandle":"handle-ended"}`, session)
	if over.status != http.StatusOK || !strings.Contains(over.body, `"ended":true`) ||
		strings.Contains(over.body, "CONTROL_HUMAN") {
		t.Errorf("POST /v1/views:heartbeat: %d %s", over.status, over.body)
	}

	if got := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/Heartbeat", `{}`, session); got.status != http.StatusBadRequest {
		t.Errorf("Heartbeat without a handle: %d %s", got.status, got.body)
	}

	// The same methods as REST, under /v1/.
	rest := b.call(t, http.MethodGet, "/v1/views/ref-2", "", session)
	if rest.status != http.StatusOK || !strings.Contains(rest.body, `"browserName":"checkout-test"`) {
		t.Errorf("GET /v1/views/ref-2: %d %s", rest.status, rest.body)
	}
	restConfirm := b.call(t, http.MethodPost, "/v1/views/ref-2:confirm", `{}`, session)
	if restConfirm.status != http.StatusOK || !strings.Contains(restConfirm.body, `"controlHandle":"handle-1"`) {
		t.Errorf("POST /v1/views/ref-2:confirm: %d %s", restConfirm.status, restConfirm.body)
	}

	// Nothing of this API may be cached, least of all the Live View address.
	for name, got := range map[string]answer{
		"Token": signedIn, "GetView": pending, "ConfirmView": confirmed, "REST confirm": restConfirm,
	} {
		if !strings.Contains(got.header.Get("Cache-Control"), "no-store") ||
			got.header.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: Cache-Control %q, Referrer-Policy %q", name,
				got.header.Get("Cache-Control"), got.header.Get("Referrer-Policy"))
		}
	}

	// agentbox saw the user's own access token and the viewer's certificate
	// on every call, and nothing else.
	bearer := " Bearer " + accessToken + " agentbox-viewer"
	want := []string{
		"GetLiveViewRequest:ref-1" + bearer,
		"RedeemLiveView:ref-1" + bearer,
		"SetBrowserControl:handle-1:VIEW_CONTROL_HUMAN" + bearer,
		"Heartbeat:handle-1" + bearer,
		"Heartbeat:handle-ended" + bearer,
		"GetLiveViewRequest:ref-2" + bearer,
		"RedeemLiveView:ref-2" + bearer,
	}
	if got := agentbox.seen(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("agentbox was called with\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A token is not a session. Whoever holds the user's agentbox access token (an
// MCP client does) must not be able to confirm a view by calling this API
// with it: only the cookie a sign-in through the page sets is accepted.
func TestViewsRefuseEverythingButACookieSession(t *testing.T) {
	agentbox := newFakeAgentbox(t)
	iss := newIssuer(t)
	accessToken := iss.token(t, "alice", resource)
	iss.answerWith(oidc.Token{TokenType: "Bearer", AccessToken: accessToken, ExpiresIn: 3600})
	b := start(t, iss, agentbox)
	session := b.signIn(t)

	const confirm = "/viewer.v1.ViewerService/ConfirmView"

	for name, test := range map[string]struct {
		headers []string
		status  int
		reason  string
	}{
		"no credentials":                {nil, http.StatusUnauthorized, ""},
		"a valid token of the caller's": {[]string{"Authorization: Bearer " + accessToken}, http.StatusUnauthorized, view.ReasonSessionRequired},
		"a token and the session": {
			[]string{"Authorization: Bearer " + accessToken, session}, http.StatusUnauthorized, view.ReasonSessionRequired,
		},
		"a token in the URL":        {nil, http.StatusUnauthorized, ""},
		"a token for the client":    {[]string{"Authorization: Bearer " + iss.token(t, "alice", clientID)}, http.StatusUnauthorized, ""},
		"a request of another site": {[]string{session, "Sec-Fetch-Site: cross-site"}, http.StatusForbidden, ""},
		"a request of a sibling":    {[]string{session, "Sec-Fetch-Site: same-site"}, http.StatusForbidden, ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := confirm
			if name == "a token in the URL" {
				path += "?access_token=" + accessToken
			}

			got := b.call(t, http.MethodPost, path, `{"ref":"ref-1"}`, test.headers...)
			if got.status != test.status || (test.reason != "" && got.reason() != test.reason) {
				t.Errorf("%d (reason %q) %s; want %d (reason %q)", got.status, got.reason(), got.body, test.status, test.reason)
			}
			if strings.Contains(got.body, "liveViewUrl") {
				t.Errorf("a Live View address was answered: %s", got.body)
			}
		})
	}

	// The heartbeat is guarded like the rest: it could keep a browser under
	// human control, so it too takes a person at the page.
	const heartbeat = "/viewer.v1.ViewerService/Heartbeat"

	for name, test := range map[string]struct {
		headers []string
		status  int
		reason  string
	}{
		"no credentials":                {nil, http.StatusUnauthorized, ""},
		"a valid token of the caller's": {[]string{"Authorization: Bearer " + accessToken}, http.StatusUnauthorized, view.ReasonSessionRequired},
		"a request of another site":     {[]string{session, "Sec-Fetch-Site: cross-site"}, http.StatusForbidden, ""},
	} {
		got := b.call(t, http.MethodPost, heartbeat, `{"controlHandle":"handle-1"}`, test.headers...)
		if got.status != test.status || (test.reason != "" && got.reason() != test.reason) {
			t.Errorf("Heartbeat with %s: %d (reason %q) %s; want %d (reason %q)",
				name, got.status, got.reason(), got.body, test.status, test.reason)
		}
	}

	// Native gRPC carries no cookie, so it never has a session.
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+accessToken)
	_, err := viewerv1.NewViewerServiceClient(b.grpc).ConfirmView(ctx, &viewerv1.ConfirmViewRequest{Ref: "ref-1"})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("gRPC ConfirmView: %v, want Unauthenticated", err)
	}

	if calls := agentbox.seen(); len(calls) != 0 {
		t.Errorf("agentbox was called: %v", calls)
	}

	// The same request from the page itself goes through.
	if got := b.call(t, http.MethodPost, confirm, `{"ref":"ref-1"}`, session, "Sec-Fetch-Site: same-origin"); got.status != http.StatusOK {
		t.Errorf("same-origin ConfirmView: %d %s", got.status, got.body)
	}
}

// Without a configured sign-in nothing is ever redeemed: there is no guest.
func TestViewsRefuseWithoutSignIn(t *testing.T) {
	agentbox := newFakeAgentbox(t)
	b := start(t, nil, agentbox)

	for _, method := range []string{"GetView", "ConfirmView"} {
		got := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/"+method, `{"ref":"ref-1"}`)
		if got.status != http.StatusBadRequest || got.reason() != view.ReasonAuthNotConfigured {
			t.Errorf("%s: %d (reason %q) %s", method, got.status, got.reason(), got.body)
		}
	}
	got := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/SetControl", `{"controlHandle":"h","control":"CONTROL_HUMAN"}`)
	if got.reason() != view.ReasonAuthNotConfigured {
		t.Errorf("SetControl: %d %s", got.status, got.body)
	}
	if authorize := b.call(t, http.MethodPost, "/auth.v1.AuthService/Authorize", `{}`); authorize.status != http.StatusNotImplemented {
		t.Errorf("Authorize: %d %s", authorize.status, authorize.body)
	}

	if calls := agentbox.seen(); len(calls) != 0 {
		t.Errorf("agentbox was called: %v", calls)
	}
}

// What agentbox says in an error never leaves the backend: only its code does.
func TestAgentboxErrorsAreAnsweredByCodeOnly(t *testing.T) {
	agentbox := newFakeAgentbox(t)
	iss := newIssuer(t)
	iss.answerWith(oidc.Token{TokenType: "Bearer", AccessToken: iss.token(t, "alice", resource), ExpiresIn: 3600})
	b := start(t, iss, agentbox)
	session := b.signIn(t)

	for name, test := range map[string]struct {
		upstream connect.Code
		status   int
		reason   string
	}{
		"not found":       {connect.CodeNotFound, http.StatusNotFound, view.ReasonViewNotFound},
		"token rejected":  {connect.CodeUnauthenticated, http.StatusForbidden, view.ReasonTokenNotAccepted},
		"policy":          {connect.CodePermissionDenied, http.StatusForbidden, view.ReasonViewRefused},
		"internal":        {connect.CodeInternal, http.StatusServiceUnavailable, view.ReasonAgentboxUnavailable},
		"not handed over": {connect.CodeFailedPrecondition, http.StatusBadRequest, view.ReasonControlUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			agentbox.fail(connect.NewError(test.upstream, "upstream text with "+liveViewURL))

			got := b.call(t, http.MethodPost, "/viewer.v1.ViewerService/ConfirmView", `{"ref":"ref-1"}`, session)
			if got.status != test.status || got.reason() != test.reason {
				t.Errorf("%d (reason %q) %s; want %d (reason %q)", got.status, got.reason(), got.body, test.status, test.reason)
			}
			if strings.Contains(got.body, "upstream text") || strings.Contains(got.body, "X-Amz-Signature") {
				t.Errorf("agentbox's own message was answered: %s", got.body)
			}
		})
	}
}

// A sign-in whose access token agentbox would not accept fails as a sign-in,
// with the reason, and sets no session.
func TestSignInRequiresAnAccessTokenForAgentbox(t *testing.T) {
	agentbox := newFakeAgentbox(t)
	iss := newIssuer(t)
	b := start(t, iss, agentbox)

	for name, token := range map[string]string{
		"an audience that is the client": iss.token(t, "alice", clientID),
		"an opaque token":                "opaque-access-token",
	} {
		t.Run(name, func(t *testing.T) {
			iss.answerWith(oidc.Token{TokenType: "Bearer", AccessToken: token, IDToken: iss.token(t, "alice", clientID)})

			got := b.call(t, http.MethodPost, "/auth.v1.AuthService/Token", `{"grantType":"authorization_code","code":"c"}`)
			if got.status != http.StatusBadRequest || !strings.Contains(got.body, "agentbox.resource") {
				t.Errorf("Token: %d %s", got.status, got.body)
			}
			if cookies := got.header.Values("Set-Cookie"); len(cookies) != 0 {
				t.Errorf("Token set cookies: %v", cookies)
			}
			if strings.Contains(got.body, token) {
				t.Errorf("the error carries the token: %s", got.body)
			}
		})
	}
}

// The sign-in names agentbox as the resource of the access token (RFC 8707).
func TestAuthorizeNamesAgentboxAsTheResource(t *testing.T) {
	b := start(t, newIssuer(t), newFakeAgentbox(t))

	got := b.call(t, http.MethodPost, "/auth.v1.AuthService/Authorize",
		`{"redirectUri":"https://viewer.example.com/auth/oidc/callback","state":"s","codeChallenge":"c"}`)
	if got.status != http.StatusOK || !strings.Contains(got.body, "resource=https%3A%2F%2Fagentbox.example.com") ||
		!strings.Contains(got.body, "client_id="+clientID) || !strings.Contains(got.body, "code_challenge_method=S256") {
		t.Errorf("Authorize: %d %s", got.status, got.body)
	}
}

// Configurations that cannot work, or must not run, stop the process.
func TestNewRefusesUnsafeConfigurations(t *testing.T) {
	iss := newIssuer(t)
	cookies, err := server.NewCookieManagerFromEnv()
	if err != nil {
		t.Fatal(err)
	}

	for name, edit := range map[string]func(*app.Config){
		"body logging":                 func(cfg *app.Config) { cfg.Apis.LogBody = true },
		"sign-in without a resource":   func(cfg *app.Config) { cfg.Dependencies.Auth = iss.provider },
		"agentbox over plain HTTP":     func(cfg *app.Config) { cfg.Agentbox.URL = "http://agentbox:8080" },
		"agentbox without certificate": func(cfg *app.Config) { cfg.Agentbox.URL = "https://agentbox:8443" },
		"an unknown protocol": func(cfg *app.Config) {
			cfg.Agentbox.URL = "https://agentbox:8443"
			cfg.Agentbox.Protocol = "rest"
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := app.DefaultConfig()
			edit(&cfg)

			if _, err := app.New(t.Context(), &cfg, cookies); err == nil {
				t.Error("app.New accepted it")
			}
		})
	}

	t.Run("apex-domain cookies", func(t *testing.T) {
		t.Setenv("CREDENTIALS_COOKIE", "*")

		if _, err := server.NewCookieManagerFromEnv(); err == nil {
			t.Error("CREDENTIALS_COOKIE=* was accepted")
		}
	})
}

// The config file shipped in the image loads through config.Init, as main
// does: no sign-in, no agentbox, nothing that calls out.
func TestShippedConfigFile(t *testing.T) {
	t.Cleanup(func() { log.SetLevel("info") })

	cfg := app.DefaultConfig()
	if err := config.Init(t.Context(), "../../configs/config.yaml", &cfg); err != nil {
		t.Fatalf("config.Init: %v", err)
	}

	limits, deadlines := cfg.Apis.RateLimit, cfg.Apis.Timeouts
	if limits == nil || limits.Default == nil || len(limits.Rules) != 2 ||
		deadlines == nil || deadlines.Default != "10s" || cfg.Apis.Reflection || cfg.Apis.LogBody {
		t.Errorf("apis = %+v", cfg.Apis)
	}
	// What it limits must be a configuration the limiter accepts.
	if _, err := ratelimit.New(*limits); err != nil {
		t.Errorf("apis.rateLimit: %v", err)
	}
	if cfg.Dependencies.Auth != nil || cfg.Dependencies.Redis != nil {
		t.Errorf("dependencies = %+v, want none: the DSNs are empty", cfg.Dependencies)
	}
	if cfg.Agentbox.URL != "" || cfg.Agentbox.Resource != "" || cfg.Agentbox.Protocol != view.ProtocolGRPC {
		t.Errorf("agentbox = %+v", cfg.Agentbox)
	}
}

// The `agentbox:` block of a config file maps onto view.Config.
func TestAgentboxConfigBlock(t *testing.T) {
	t.Cleanup(func() { log.SetLevel("info") })

	path := filepath.Join(t.TempDir(), "config.yaml")
	file := "agentbox:\n  url: https://agentbox-internal:8443\n  resource: https://agentbox.example.com\n" +
		"  protocol: connect\n  tls:\n    certFile: /tls/tls.crt\n    keyFile: /tls/tls.key\n" +
		"    caFile: /tls/ca.crt\n    serverName: agentbox-internal\n"
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := app.DefaultConfig()
	if err := config.Init(t.Context(), path, &cfg); err != nil {
		t.Fatalf("config.Init: %v", err)
	}

	want := view.Config{
		URL: "https://agentbox-internal:8443", Resource: "https://agentbox.example.com", Protocol: view.ProtocolConnect,
		TLS: view.TLSConfig{
			CertFile: "/tls/tls.crt", KeyFile: "/tls/tls.key", CAFile: "/tls/ca.crt", ServerName: "agentbox-internal",
		},
	}
	if cfg.Agentbox != want {
		t.Errorf("agentbox = %+v, want %+v", cfg.Agentbox, want)
	}
}
