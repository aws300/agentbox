// Tests for CookieAuthMiddleware singleflight token refresh behavior.
//
// These tests use standard concurrency patterns (sync.WaitGroup) rather than
// testing/synctest because the middleware calls real HTTP endpoints via
// httptest.Server, and synctest prohibits network I/O within a bubble.
// The oidc_test.go file demonstrates synctest usage for time-dependent tests.
//
// To test the 10-second refresh timeout deterministically with synctest, one
// would need to replace http.DefaultClient.Do with a fake transport that
// participates in the synctest bubble's virtual clock (e.g., using
// time.Sleep inside the handler). This is left as a future enhancement.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ti/common-go/dependencies/oidc"
)

// testAccessToken has the shape of a JWT; these tests do not validate it.
const testAccessToken = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6InRlc3QifQ.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature"

// newTestCookieManager creates a CookieManager with a deterministic key for testing.
func newTestCookieManager() *CookieManager {
	// 32 bytes of zeros encoded as base64 (valid AES-256 key for test use).
	key := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	cm := &CookieManager{}
	aead, err := newAEADFromBase64(key)
	if err != nil {
		panic(err)
	}
	cm.primary = aead
	return cm
}

// setupMockTokenServer creates a test HTTP server that responds to token refresh
// requests. It returns the server and a counter for how many requests were received.
// When gate is non-nil, the handler blocks until the channel is closed, ensuring
// all concurrent callers are queued in singleflight before the response is sent.
func setupMockTokenServer(t *testing.T, gate <-chan struct{}) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requestCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		// Wait for the gate to open before responding, allowing all concurrent
		// callers to queue up in singleflight.
		if gate != nil {
			<-gate
		}

		w.Header().Set("Content-Type", "application/json")
		resp := oidc.Token{
			// The session is the ACCESS token; an ID token is never kept.
			AccessToken:      testAccessToken,
			RefreshToken:     "new-refresh-token",
			IDToken:          "id-token-that-must-never-be-used",
			ExpiresIn:        3600,
			RefreshExpiresIn: 86400,
		}
		json.NewEncoder(w).Encode(resp)
	}))
	return srv, &requestCount
}

// setupFailingTokenServer creates a test HTTP server that returns a 401 error.
func setupFailingTokenServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
}

// newTestProvider creates an oidc.Provider with a mock discovery document pointing
// to the given token endpoint URL.
func newTestProvider(tokenEndpoint string, opts ...oidc.Option) *oidc.Provider {
	return oidc.NewFromDiscovery(
		oidc.Config{
			Issuer:            "https://test-issuer.example.com",
			ClientID:          "test-client-id",
			ClientSecret:      "test-client-secret",
			Scope:             oidc.DefaultScope,
			RPInitiatedLogout: true,
		},
		oidc.Discovery{
			Issuer:        "https://test-issuer.example.com",
			TokenEndpoint: tokenEndpoint,
		},
		opts...,
	)
}

// newTestMiddleware uses one provider as the OAuth client and as the session
// verifier, which is all these tests need: none of them validates a token.
func newTestMiddleware(cm *CookieManager, tokenEndpoint string) *CookieAuthMiddleware {
	provider := newTestProvider(tokenEndpoint)

	return NewCookieAuthMiddleware(cm, provider, provider)
}

func TestCookieAuthMiddleware_SingleflightCoalescing(t *testing.T) {
	// Use a channel gate to guarantee all goroutines are queued in singleflight
	// before the server responds. This avoids relying on wall-clock timing.
	gate := make(chan struct{})
	srv, requestCount := setupMockTokenServer(t, gate)
	defer srv.Close()

	cm := newTestCookieManager()
	provider := newTestProvider(srv.URL + "/token")
	mw := NewCookieAuthMiddleware(cm, provider, provider)

	refreshToken := "test-refresh-token-123"
	encryptedRefresh, err := cm.Encrypt(refreshToken)
	if err != nil {
		t.Fatalf("encrypt refresh token: %v", err)
	}

	// Launch multiple concurrent refresh requests with the same token.
	const concurrency = 5
	var wg sync.WaitGroup
	var started sync.WaitGroup
	started.Add(concurrency)
	wg.Add(concurrency)
	for i := range concurrency {
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/api/test", nil)
			req.AddCookie(&http.Cookie{Name: CookieRefreshName, Value: encryptedRefresh})
			rec := httptest.NewRecorder()
			// Signal that this goroutine has started.
			started.Done()
			mw.applyCookieAuth(rec, req)
		}(i)
	}

	// Wait for all goroutines to start, then open the gate so the server
	// responds. This ensures all callers are in-flight when the response arrives.
	started.Wait()
	close(gate)
	wg.Wait()

	// The key assertion: singleflight should coalesce concurrent requests
	// into a single HTTP call to the token endpoint.
	count := requestCount.Load()
	if count != 1 {
		t.Errorf("expected 1 request to token endpoint (singleflight coalescing), got %d", count)
	}
}

func TestCookieAuthMiddleware_SuccessfulRefresh_SetsCookiesAndBearer(t *testing.T) {
	srv, _ := setupMockTokenServer(t, nil)
	defer srv.Close()

	cm := newTestCookieManager()
	provider := newTestProvider(srv.URL + "/token")
	mw := NewCookieAuthMiddleware(cm, provider, provider)

	refreshToken := "test-refresh-token-for-success"
	encryptedRefresh, err := cm.Encrypt(refreshToken)
	if err != nil {
		t.Fatalf("encrypt refresh token: %v", err)
	}

	req := httptest.NewRequest("GET", "/api/test", nil)
	req.AddCookie(&http.Cookie{Name: CookieRefreshName, Value: encryptedRefresh})
	rec := httptest.NewRecorder()

	mw.applyCookieAuth(rec, req)

	// Verify that a Bearer header was injected.
	auth := req.Header.Get("Authorization")
	if auth == "" {
		t.Error("expected Authorization header to be set after refresh")
	}
	if auth != "Bearer "+testAccessToken {
		t.Errorf("Authorization = %q, want the refreshed access token", auth)
	}
	if !SessionFromCookie(req.Context()) {
		t.Error("a refreshed cookie session must be marked as one")
	}

	// Verify that Set-Cookie headers are present (refresh + token cookies).
	cookies := rec.Header()["Set-Cookie"]
	if len(cookies) < 2 {
		t.Errorf("expected at least 2 Set-Cookie headers (refresh + token), got %d", len(cookies))
	}
}

func TestCookieAuthMiddleware_FailedRefresh_ClearsCookies(t *testing.T) {
	srv := setupFailingTokenServer(t)
	defer srv.Close()

	cm := newTestCookieManager()
	provider := newTestProvider(srv.URL + "/token")
	mw := NewCookieAuthMiddleware(cm, provider, provider)

	refreshToken := "test-refresh-token-for-failure"
	encryptedRefresh, err := cm.Encrypt(refreshToken)
	if err != nil {
		t.Fatalf("encrypt refresh token: %v", err)
	}

	req := httptest.NewRequest("GET", "/api/test", nil)
	req.AddCookie(&http.Cookie{Name: CookieRefreshName, Value: encryptedRefresh})
	rec := httptest.NewRecorder()

	mw.applyCookieAuth(rec, req)

	refreshErr := cookieAuthErrorFromContext(req.Context())
	if refreshErr == nil {
		t.Fatal("expected refresh failure to be preserved on request context")
	}

	// Verify that cookies are cleared (Max-Age=-1).
	cookies := rec.Header()["Set-Cookie"]
	if len(cookies) < 2 {
		t.Errorf("expected at least 2 clear-cookies, got %d", len(cookies))
	}
	// Verify both cookie names are cleared.
	foundRefresh := false
	foundToken := false
	for _, c := range cookies {
		if strings.Contains(c, CookieRefreshName) {
			foundRefresh = true
		}
		if strings.Contains(c, CookieTokenName) {
			foundToken = true
		}
	}
	if !foundRefresh {
		t.Error("expected credentials_refresh cookie to be cleared")
	}
	if !foundToken {
		t.Error("expected credentials_token cookie to be cleared")
	}

	// Verify no Authorization header was set.
	if auth := req.Header.Get("Authorization"); auth != "" {
		t.Errorf("expected no Authorization header after failed refresh, got %q", auth)
	}
}

func TestCookieAuthMiddleware_ExistingAuthHeader_Passthrough(t *testing.T) {
	srv, requestCount := setupMockTokenServer(t, nil)
	defer srv.Close()

	cm := newTestCookieManager()
	provider := newTestProvider(srv.URL + "/token")
	mw := NewCookieAuthMiddleware(cm, provider, provider)

	req := httptest.NewRequest("GET", "/api/test", nil)
	req.Header.Set("Authorization", "Bearer existing-token")
	rec := httptest.NewRecorder()

	mw.applyCookieAuth(rec, req)

	// Verify the existing Authorization header is unchanged.
	if auth := req.Header.Get("Authorization"); auth != "Bearer existing-token" {
		t.Errorf("expected existing token preserved, got %q", auth)
	}
	// No token endpoint call should have been made.
	if count := requestCount.Load(); count != 0 {
		t.Errorf("expected 0 requests to token endpoint, got %d", count)
	}
	// A token the caller sent itself is not a session of the page.
	if SessionFromCookie(req.Context()) {
		t.Error("a request with its own Authorization header must not be a cookie session")
	}
}

func TestCookieAuthMiddleware_NilMiddleware_ReturnsHandler(t *testing.T) {
	// When NewCookieAuthMiddleware returns nil, Wrap should pass through.
	var mw *CookieAuthMiddleware
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	wrapped := mw.Wrap(handler)
	req := httptest.NewRequest("GET", "/api/test", nil)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
}

func TestCookieAuthMiddleware_NativeGRPCBypassesCookies(t *testing.T) {
	t.Parallel()

	srv, requestCount := setupMockTokenServer(t, nil)
	t.Cleanup(srv.Close)

	cm := newTestCookieManager()
	mw := newTestMiddleware(cm, srv.URL+"/token")
	refreshToken, err := cm.Encrypt("native-grpc-refresh-token")
	if err != nil {
		t.Fatalf("encrypt refresh token: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/auth.v1.AuthService/GetUserInfo", nil)
	req.Header.Set("Content-Type", "application/grpc+proto")
	req.AddCookie(&http.Cookie{Name: CookieRefreshName, Value: refreshToken})
	recorder := httptest.NewRecorder()
	wrapped := mw.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "" {
			t.Errorf("native gRPC Authorization = %q, want empty", got)
		}
	}))

	wrapped.ServeHTTP(recorder, req)

	if got := requestCount.Load(); got != 0 {
		t.Fatalf("native gRPC refresh calls = %d, want 0", got)
	}
	if got := recorder.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("native gRPC Set-Cookie = %v, want none", got)
	}
}

// The refresh round trip is shared by every request carrying the same refresh
// token. The request that started it going away must not fail the others.
func TestCookieAuthMiddleware_SingleflightSurvivesFirstCallerCancel(t *testing.T) {
	gate := make(chan struct{})
	srv, requestCount := setupMockTokenServer(t, gate)
	defer srv.Close()

	mw := newTestMiddleware(newTestCookieManager(), srv.URL+"/token")

	const refreshToken = "shared-refresh-token"

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	firstErr := make(chan error, 1)
	go func() {
		_, err := mw.refreshSingleflight(firstCtx, refreshToken)
		firstErr <- err
	}()

	// The first caller owns the in-flight request once the IdP has seen it.
	for requestCount.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	second := make(chan error, 1)
	var secondToken *oidc.Token
	go func() {
		var err error
		secondToken, err = mw.refreshSingleflight(t.Context(), refreshToken)
		second <- err
	}()
	// Let the second caller join the flight; if it has not yet, it starts its
	// own request, which the request count below catches.
	time.Sleep(50 * time.Millisecond)

	cancelFirst()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller error = %v, want context.Canceled", err)
	}

	close(gate)
	if err := <-second; err != nil {
		t.Fatalf("second caller failed after the first one was cancelled: %v", err)
	}
	if secondToken.AccessToken != testAccessToken {
		t.Errorf("second caller token = %+v", secondToken)
	}
	if got := requestCount.Load(); got != 1 {
		t.Errorf("token endpoint requests = %d, want 1", got)
	}
}

// A request that stopped waiting for the refresh does not know its outcome and
// must not clear the cookies a successful refresh is about to rotate.
func TestCookieAuthMiddleware_CancelledRequestKeepsCookies(t *testing.T) {
	gate := make(chan struct{})
	srv, _ := setupMockTokenServer(t, gate)
	defer srv.Close()
	defer close(gate)

	cm := newTestCookieManager()
	mw := newTestMiddleware(cm, srv.URL+"/token")
	encryptedRefresh, err := cm.Encrypt("refresh-token-of-a-cancelled-request")
	if err != nil {
		t.Fatalf("encrypt refresh token: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest("GET", "/api/test", nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: CookieRefreshName, Value: encryptedRefresh})
	rec := httptest.NewRecorder()

	mw.applyCookieAuth(rec, req)

	if cookies := rec.Header()["Set-Cookie"]; len(cookies) != 0 {
		t.Errorf("Set-Cookie = %v, want none", cookies)
	}
}
