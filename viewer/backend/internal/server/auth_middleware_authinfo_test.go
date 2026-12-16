package server

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/grpc-ecosystem/go-grpc-middleware/v2/metadata"
	"github.com/ti/common-go/grpcmux/mux"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ti/common-go/dependencies/oidc"
)

// TestNewAuthFunc_PopulatesAuthInfo verifies that a validated OIDC token results
// in mux.AuthInfo carrying user_id (sub) and client_id (aud) — which is what
// makes common-go's injectAuthInfo stamp those fields onto every request log
// line. This exercises the exact production NewAuthFunc code path.
func TestNewAuthFunc_PopulatesAuthInfo(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	const kid = "test-key-1"

	provider := oidc.NewFromDiscovery(
		oidc.Config{Issuer: "https://test-issuer.example.com", ClientID: "test-client"},
		oidc.Discovery{Issuer: "https://test-issuer.example.com"},
		oidc.WithKeys(map[string]*rsa.PublicKey{kid: &priv.PublicKey}),
	)

	token := signRS256(t, priv, kid, map[string]any{
		"iss": "https://test-issuer.example.com/",
		"sub": "user-abc-123",
		"aud": []string{"another-service", "test-client"},
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	})

	// Simulate what the grpcmux HTTP interceptor does: put the Authorization
	// header into gRPC incoming metadata before calling the AuthFunc.
	md := metadata.MD{}
	md.Set("authorization", "Bearer "+token)
	ctx := md.ToIncoming(context.Background())

	authFunc := NewAuthFunc(provider, provider)
	ctx, err = authFunc(ctx)
	if err != nil {
		t.Fatalf("authFunc returned error: %v", err)
	}

	info, ok := mux.AuthInfoFromContext(ctx)
	if !ok {
		t.Fatal("expected mux.AuthInfo in context, got none")
	}
	if got := info.GetUserID(); got != "user-abc-123" {
		t.Errorf("user_id = %q, want %q", got, "user-abc-123")
	}
	if got := info.GetClientID(); got != "test-client" {
		t.Errorf("client_id = %q, want %q", got, "test-client")
	}
}

func signRS256(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	header := map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"}
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	input := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// TestNewAuthFunc_ClaimRules verifies the auth URI claim rules: a valid token
// whose groups claim misses every allowed value is 403, not 401, a token with
// an allowed group passes, and a singular "group" claim is not read for a
// "groups" rule (no claim aliasing).
func TestNewAuthFunc_ClaimRules(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	const kid = "test-key-1"

	q, _ := url.ParseQuery("scope=openid&groups=labs%20admin")
	policy, err := oidc.ParseAccessPolicy(q)
	if err != nil {
		t.Fatalf("ParseAccessPolicy: %v", err)
	}

	provider := oidc.NewFromDiscovery(
		oidc.Config{Issuer: "https://test-issuer.example.com", ClientID: "test-client", Access: policy},
		oidc.Discovery{Issuer: "https://test-issuer.example.com"},
		oidc.WithKeys(map[string]*rsa.PublicKey{kid: &priv.PublicKey}),
	)

	callClaim := func(claim string, groups any, exp time.Time) codes.Code {
		token := signRS256(t, priv, kid, map[string]any{
			"iss": "https://test-issuer.example.com", "sub": "u1", "aud": "test-client",
			"exp": exp.Unix(), claim: groups,
		})
		md := metadata.MD{}
		md.Set("authorization", "Bearer "+token)
		_, err := NewAuthFunc(provider, provider)(md.ToIncoming(context.Background()))
		return status.Code(err)
	}
	call := func(groups any, exp time.Time) codes.Code { return callClaim("groups", groups, exp) }

	if got := callClaim("group", []string{"labs"}, time.Now().Add(time.Hour)); got != codes.PermissionDenied {
		t.Errorf("singular group claim: code = %v, want PermissionDenied", got)
	}
	if got := call([]string{"labs"}, time.Now().Add(time.Hour)); got != codes.OK {
		t.Errorf("group labs: code = %v, want OK", got)
	}
	if got := call("users admin", time.Now().Add(time.Hour)); got != codes.OK {
		t.Errorf("group \"users admin\": code = %v, want OK", got)
	}
	if got := call([]string{"users"}, time.Now().Add(time.Hour)); got != codes.PermissionDenied {
		t.Errorf("group users: code = %v, want PermissionDenied", got)
	}
	if got := call([]string{"users"}, time.Now().Add(-time.Hour)); got != codes.Unauthenticated {
		t.Errorf("expired token: code = %v, want Unauthenticated (401 before 403)", got)
	}
}
