package wsgrant_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/wsgrant"
	"github.com/aws300/agentbox/backend/internal/wsgrant/wsgranttest"
)

const (
	fileSystem  = "fs-0123456789abcdef0"
	account     = "000000000000"
	accessPoint = "arn:aws:elasticfilesystem:us-west-2:000000000000:access-point/fsap-0123456789abcdef0"
	issuerName  = "https://caller.example.com"
	audience    = "https://agentbox.example.com"
	bearer      = "example.delegated-token.not-real"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

type fixture struct {
	signer *wsgranttest.Signer
	v      *wsgrant.Verifier
	clock  *clock
	cfg    *config.Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	signer := wsgranttest.New(t, issuerName, audience)
	cl := &clock{t: time.Now()}

	cfg := &config.Config{
		AWS: config.AWS{Region: "us-west-2"},
		Environments: []config.Environment{
			{
				Name: "tools", Backend: config.BackendRuntime,
				Runtime: config.RuntimeEnv{ARN: "arn:rt", Daemon: "boxd", DaemonPort: 8000, AllowedPorts: []int{8000}},
				Workspace: config.WorkspaceEnv{
					Enabled: true, Type: "efs", FileSystemID: fileSystem, Region: "us-west-2",
					MountRoleARN: "arn:aws:iam::" + account + ":role/mount", MountPath: "/workspace",
					GrantIssuers: []config.GrantIssuer{{Issuer: issuerName, JWKSURI: signer.URL, Audience: audience}},
				},
			},
			{Name: "code", Backend: config.BackendCodeInterpreter},
		},
	}

	store := coretest.NewStore()
	store.Now = cl.Now

	return &fixture{
		signer: signer, clock: cl, cfg: cfg,
		v: wsgrant.New(cfg, store, wsgrant.WithClock(cl.Now)),
	}
}

func (f *fixture) claims() map[string]any {
	return f.signer.Claims(bearer, fileSystem, accessPoint, f.clock.Now())
}

func (f *fixture) verify(t *testing.T, grant string) (*core.WorkspaceGrant, error) {
	t.Helper()

	return f.v.Verify(context.Background(), "tools", grant, wsgranttest.TokenHash(bearer))
}

// wantRefusal checks the code and the word of a refusal, and that the
// message holds nothing of the grant or of the token.
func wantRefusal(t *testing.T, err error, code core.Code, word, grant string) {
	t.Helper()

	if err == nil {
		t.Fatalf("accepted, want %s", word)
	}

	e := core.AsError(err)
	if e.Code != code || !strings.HasPrefix(e.Message, word+": ") {
		t.Fatalf("refusal = code %d %q, want code %d %s", e.Code, e.Message, code, word)
	}

	for _, secret := range append(strings.Split(grant, "."), bearer, wsgranttest.TokenHash(bearer)) {
		if len(secret) >= 16 && strings.Contains(err.Error(), secret) {
			t.Fatalf("the refusal quotes a part of the grant or the token: %q", err.Error())
		}
	}
}

func TestVerifyAccepts(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	g, err := f.verify(t, f.signer.Sign(t, f.claims()))
	if err != nil {
		t.Fatalf("a valid grant: %v", err)
	}

	if g.AccessPointARN != accessPoint || g.FileSystemID != fileSystem || g.Region != "us-west-2" ||
		g.MountPath != "/workspace" || g.Mode != "rw" || g.Type != "efs" {
		t.Fatalf("grant = %+v", g)
	}

	// Unknown claims and members are ignored; identity is never read from one.
	c := f.claims()
	c["sub"] = "somebody"
	c["tenant"] = "t1"
	c["workspace"].(map[string]any)["note"] = "x" //nolint:forcetypeassert // test data

	if _, err = f.verify(t, f.signer.Sign(t, c)); err != nil {
		t.Fatalf("a grant with unknown claims: %v", err)
	}

	// Within the skew on both sides.
	c = f.signer.Claims(bearer, fileSystem, accessPoint, f.clock.Now().Add(20*time.Second))
	if _, err = f.verify(t, f.signer.Sign(t, c)); err != nil {
		t.Fatalf("a grant issued 20 s ahead: %v", err)
	}

	c = f.signer.Claims(bearer, fileSystem, accessPoint, f.clock.Now().Add(-2*time.Minute-20*time.Second))
	if _, err = f.verify(t, f.signer.Sign(t, c)); err != nil {
		t.Fatalf("a grant expired 20 s ago: %v", err)
	}
}

// TestVerifyRefuses: every grant that is not exactly what the contract
// allows is refused with the contract's word and code.
func TestVerifyRefuses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	ws := func(c map[string]any) map[string]any { return c["workspace"].(map[string]any) } //nolint:forcetypeassert // test data
	now := f.clock.Now()

	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	header := func(h map[string]any) func(map[string]any) string {
		return func(c map[string]any) string { return wsgranttest.SignWith(t, f.signer.Key(), h, c) }
	}

	cases := []struct {
		name   string
		code   core.Code
		word   string
		change func(c map[string]any)
		sign   func(c map[string]any) string
	}{
		// Not a grant at all.
		{name: "alg none", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: header(map[string]any{"alg": "none", "kid": wsgranttest.KeyID})},
		{name: "alg HS256", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: header(map[string]any{"alg": "HS256", "kid": wsgranttest.KeyID})},
		{name: "alg RS256", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: header(map[string]any{"alg": "RS256", "kid": wsgranttest.KeyID})},
		{name: "no kid", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: header(map[string]any{"alg": "ES256", "typ": "JWT"})},
		{name: "unknown kid", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: header(map[string]any{"alg": "ES256", "kid": "nobody"})},
		{name: "another key under the known kid", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: func(c map[string]any) string {
				return wsgranttest.SignWith(t, other, map[string]any{"alg": "ES256", "kid": wsgranttest.KeyID}, c)
			}},
		{name: "a key in the header", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: func(c map[string]any) string {
				return wsgranttest.SignWith(t, other, map[string]any{
					"alg": "ES256", "kid": "mine", "jwk": wsgranttest.JWK(&other.PublicKey, "mine"),
				}, c)
			}},
		{name: "two segments", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: func(c map[string]any) string {
				g := f.signer.Sign(t, c)

				return g[:strings.LastIndexByte(g, '.')]
			}},
		{name: "padded base64", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: func(c map[string]any) string { return f.signer.Sign(t, c) + "==" }},
		{name: "a changed payload", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			sign: func(c map[string]any) string {
				parts := strings.Split(f.signer.Sign(t, c), ".")
				ws(c)["access_point_arn"] = strings.Replace(accessPoint, "fsap-0123", "fsap-9999", 1)
				forged := strings.Split(f.signer.Sign(t, c), ".")

				return parts[0] + "." + forged[1] + "." + parts[2]
			}},
		{name: "too long", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			change: func(c map[string]any) { c["pad"] = strings.Repeat("x", 5000) }},
		{name: "claims of the wrong type", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			change: func(c map[string]any) { c["workspace"] = "efs" }},
		{name: "no jti", code: core.CodeInvalid, word: core.WorkspaceGrantInvalid,
			change: func(c map[string]any) { delete(c, "jti") }},

		// Not for this service.
		{name: "another issuer", code: core.CodeForbidden, word: core.WorkspaceGrantAudience,
			change: func(c map[string]any) { c["iss"] = "https://evil.example.com" }},
		{name: "no issuer", code: core.CodeForbidden, word: core.WorkspaceGrantAudience,
			change: func(c map[string]any) { delete(c, "iss") }},
		{name: "another audience", code: core.CodeForbidden, word: core.WorkspaceGrantAudience,
			change: func(c map[string]any) { c["aud"] = "spiffe://agentx.internal/mcp-rs" }},
		{name: "audience with a trailing slash", code: core.CodeForbidden, word: core.WorkspaceGrantAudience,
			change: func(c map[string]any) { c["aud"] = audience + "/" }},
		{name: "audience as an array", code: core.CodeForbidden, word: core.WorkspaceGrantAudience,
			change: func(c map[string]any) { c["aud"] = []string{audience} }},
		{name: "no audience", code: core.CodeForbidden, word: core.WorkspaceGrantAudience,
			change: func(c map[string]any) { delete(c, "aud") }},

		// Not now.
		{name: "expired", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) {
				c["iat"], c["nbf"], c["exp"] = now.Unix()-300, now.Unix()-300, now.Unix()-31
			}},
		{name: "not yet valid", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) { c["nbf"] = now.Unix() + 31 }},
		{name: "issued in the future", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) {
				c["iat"], c["nbf"], c["exp"] = now.Unix()+60, now.Unix()+60, now.Unix()+120
			}},
		{name: "lives longer than 300 s", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) { c["exp"] = now.Unix() + 301 }},
		{name: "no exp", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) { delete(c, "exp") }},
		{name: "no iat", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) { delete(c, "iat") }},
		{name: "no nbf", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) { delete(c, "nbf") }},
		{name: "exp as a fraction", code: core.CodeForbidden, word: core.WorkspaceGrantExpired,
			change: func(c map[string]any) { c["exp"] = float64(now.Unix()) + 60.5 }},

		// Not this workspace.
		{name: "no workspace", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { delete(c, "workspace") }},
		{name: "s3files", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { ws(c)["type"] = "s3files" }},
		{name: "read-only", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { ws(c)["mode"] = "ro" }},
		{name: "another mount path", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { ws(c)["mount_path"] = "/etc" }},
		{name: "another file system", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { ws(c)["file_system_id"] = "fs-0fedcba9876543210" }},
		{name: "another account", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) {
				ws(c)["access_point_arn"] = strings.Replace(accessPoint, account, "111111111111", 1)
			}},
		{name: "another region", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) {
				ws(c)["access_point_arn"] = strings.Replace(accessPoint, "us-west-2", "us-east-1", 1)
			}},
		{name: "an access point id, not an ARN", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { ws(c)["access_point_arn"] = "fsap-0123456789abcdef0" }},
		{name: "an ARN with a mount option", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { ws(c)["access_point_arn"] = accessPoint + ",rw" }},
		{name: "a file system ARN", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) {
				ws(c)["access_point_arn"] = "arn:aws:elasticfilesystem:us-west-2:" + account + ":file-system/" + fileSystem
			}},
		{name: "a member missing", code: core.CodeForbidden, word: core.WorkspaceGrantScope,
			change: func(c map[string]any) { delete(ws(c), "mode") }},

		// Not this request.
		{name: "no ath", code: core.CodeForbidden, word: core.WorkspaceGrantBinding,
			change: func(c map[string]any) { delete(c, "ath") }},
		{name: "the ath of another token", code: core.CodeForbidden, word: core.WorkspaceGrantBinding,
			change: func(c map[string]any) { c["ath"] = wsgranttest.TokenHash("another.token.value") }},
		{name: "the token itself as ath", code: core.CodeForbidden, word: core.WorkspaceGrantBinding,
			change: func(c map[string]any) { c["ath"] = bearer }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := f.claims()
			if tc.change != nil {
				tc.change(c)
			}

			sign := tc.sign
			if sign == nil {
				sign = func(c map[string]any) string { return f.signer.Sign(t, c) }
			}

			grant := sign(c)
			_, err := f.verify(t, grant)
			wantRefusal(t, err, tc.code, tc.word, grant)
		})
	}
}

// TestBinding: a grant is worth nothing with another access token than the
// one it was issued for, and nothing without one.
func TestBinding(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	grant := f.signer.Sign(t, f.claims())

	for _, hash := range []string{wsgranttest.TokenHash("another.token.value"), "", bearer} {
		_, err := f.v.Verify(context.Background(), "tools", grant, hash)
		wantRefusal(t, err, core.CodeForbidden, core.WorkspaceGrantBinding, grant)
	}

	if _, err := f.verify(t, grant); err != nil {
		t.Fatalf("with its own token: %v", err)
	}
}

func TestNotEnabled(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	grant := f.signer.Sign(t, f.claims())

	for _, env := range []string{"code", "nowhere"} {
		_, err := f.v.Verify(context.Background(), env, grant, wsgranttest.TokenHash(bearer))
		wantRefusal(t, err, core.CodeUnsupported, core.WorkspaceNotEnabled, grant)
	}

	if f.signer.Fetches.Load() != 0 {
		t.Fatal("keys were fetched for an environment without a workspace")
	}
}

// TestReplay: a grant makes one box. Given back, it can be used once more;
// after its expiry the memory of it may go.
func TestReplay(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	ctx := context.Background()
	grant := f.signer.Sign(t, f.claims())

	first, err := f.verify(t, grant)
	if err != nil {
		t.Fatal(err)
	}

	if err = f.v.Consume(ctx, first); err != nil {
		t.Fatalf("first use: %v", err)
	}

	// The same grant again, verified by another request.
	second, err := f.verify(t, grant)
	if err != nil {
		t.Fatal(err)
	}

	wantRefusal(t, f.v.Consume(ctx, second), core.CodeForbidden, core.WorkspaceGrantReplayed, grant)

	// Giving back what one does not hold changes nothing.
	f.v.Restore(ctx, second)
	wantRefusal(t, f.v.Consume(ctx, second), core.CodeForbidden, core.WorkspaceGrantReplayed, grant)

	// The creation that used it made nothing: it is usable again, once.
	f.v.Restore(ctx, first)

	if err = f.v.Consume(ctx, second); err != nil {
		t.Fatalf("after it was given back: %v", err)
	}

	wantRefusal(t, f.v.Consume(ctx, first), core.CodeForbidden, core.WorkspaceGrantReplayed, grant)

	// Another grant is another use.
	other, err := f.verify(t, f.signer.Sign(t, f.claims()))
	if err != nil {
		t.Fatal(err)
	}

	if err = f.v.Consume(ctx, other); err != nil {
		t.Fatalf("another grant: %v", err)
	}
}

// TestKeys: keys come from the configured address only, are cached, and an
// unknown kid causes at most one fetch a minute.
func TestKeys(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for range 3 {
		if _, err := f.verify(t, f.signer.Sign(t, f.claims())); err != nil {
			t.Fatal(err)
		}
	}

	if n := f.signer.Fetches.Load(); n != 1 {
		t.Fatalf("%d fetches for three grants, want 1", n)
	}

	unknown := func() string {
		return wsgranttest.SignWith(t, f.signer.Key(), map[string]any{"alg": "ES256", "kid": "next"}, f.claims())
	}

	// An unknown kid: no fetch within a minute of the last one, one after.
	g := unknown()
	_, err := f.verify(t, g)
	wantRefusal(t, err, core.CodeInvalid, core.WorkspaceGrantInvalid, g)

	if n := f.signer.Fetches.Load(); n != 1 {
		t.Fatalf("%d fetches, want no second one within a minute", n)
	}

	f.clock.Add(61 * time.Second)

	for range 3 {
		g = unknown()
		_, err = f.verify(t, g)
		wantRefusal(t, err, core.CodeInvalid, core.WorkspaceGrantInvalid, g)
	}

	if n := f.signer.Fetches.Load(); n != 2 {
		t.Fatalf("%d fetches, want exactly one for the unknown kid", n)
	}

	// The signer rotates: the new key is found by the next fetch.
	f.signer.AddKey(wsgranttest.JWK(&f.signer.Key().PublicKey, "next"))
	f.clock.Add(61 * time.Second)

	if _, err = f.verify(t, unknown()); err != nil {
		t.Fatalf("after the rotation: %v", err)
	}
}

// TestKeysUnavailable: without keys nothing is accepted, and the answer says
// that it is the keys.
func TestKeysUnavailable(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.signer.Fail(http.StatusBadGateway)

	grant := f.signer.Sign(t, f.claims())
	_, err := f.verify(t, grant)
	wantRefusal(t, err, core.CodeUnavailable, core.WorkspaceGrantKeys, grant)

	// Back again: the next fetch is allowed after a minute.
	f.signer.Fail(0)
	f.clock.Add(61 * time.Second)

	if _, err = f.verify(t, grant); err != nil {
		t.Fatalf("after the address came back: %v", err)
	}

	// Cached keys are used while the address is down, for an hour at most.
	f.signer.Fail(http.StatusBadGateway)
	f.clock.Add(30 * time.Minute)

	if _, err = f.verify(t, f.signer.Sign(t, f.claims())); err != nil {
		t.Fatalf("with cached keys: %v", err)
	}

	f.clock.Add(31 * time.Minute)

	grant = f.signer.Sign(t, f.claims())
	_, err = f.verify(t, grant)
	wantRefusal(t, err, core.CodeUnavailable, core.WorkspaceGrantKeys, grant)
}

// TestOnlyP256: a key of another kind in the set is not used, whatever kid
// a grant names.
func TestOnlyP256(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	f.signer.AddKey(wsgranttest.JWK(&p384.PublicKey, "p384"))
	f.signer.AddKey(map[string]any{
		"kty": "oct", "kid": "hmac", "k": base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
	})

	for _, kid := range []string{"p384", "hmac"} {
		g := wsgranttest.SignWith(t, f.signer.Key(), map[string]any{"alg": "ES256", "kid": kid}, f.claims())
		_, err = f.verify(t, g)
		wantRefusal(t, err, core.CodeInvalid, core.WorkspaceGrantInvalid, g)
	}

	// The set is still good for its P-256 key.
	if _, err = f.verify(t, f.signer.Sign(t, f.claims())); err != nil {
		t.Fatal(err)
	}
}
