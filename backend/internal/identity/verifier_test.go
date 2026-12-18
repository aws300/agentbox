package identity

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

var (
	delegatedAct = map[string]any{"kind": "agent", "sub": "2097693221884055552", "project_id": "team-a"}
	workloadInfo = map[string]any{"iss": "https://platform.test", "sub": "agent-7", "idp": "idp-1"}
)

// The six sample token categories that the issuer mapping was checked against at design time.
func TestVerifySamples(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)

	accepted := []struct {
		name   string
		claims map[string]any
		kind   core.Kind
		actor  string
		user   bool
	}{
		{"user", e.base(), core.KindUser, "", true},
		{"delegated", e.with(map[string]any{"act": delegatedAct}), core.KindDelegated, "2097693221884055552", true},
		{"workload", e.with(map[string]any{"sub": "wl-1", "workload": workloadInfo}), core.KindWorkload, "", false},
	}

	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p, err := e.v.Verify(context.Background(), e.sign(tc.claims))
			if err != nil {
				t.Fatal(err)
			}

			if p.Kind != tc.kind || p.Actor != tc.actor || (p.UserKey != "") != tc.user {
				t.Fatalf("kind %q actor %q user key %q", p.Kind, p.Actor, p.UserKey)
			}

			if p.Issuer != issuerA || p.IssuerName != "a" || len(p.Partition) != 1 || p.Partition[0] != "team-a" {
				t.Fatalf("issuer or partition: %+v", p)
			}

			if !p.HasScope(core.ScopeBoxUse) || p.HasScope(core.ScopeSearchUse) {
				t.Fatalf("scopes %v", p.Scopes)
			}

			if p.OwnerKey == "" || p.QuotaKey == "" || p.TokenID != TokenID(issuerA, "jti-1") {
				t.Fatalf("keys: %+v", p)
			}

			if !p.ExpiresAt.Equal(e.clock.Now().Add(300 * time.Second)) {
				t.Fatalf("expires at %v", p.ExpiresAt)
			}

			if p.AWSTags["Project"] != "team-a" {
				t.Fatalf("aws tags %v", p.AWSTags)
			}
		})
	}

	rejected := map[string]map[string]any{
		"id token with at_hash":      e.with(map[string]any{"at_hash": "x9Zk"}),
		"machine token without sub":  e.with(map[string]any{"sub": nil, "client_id": "svc"}),
		"key-bound workload token":   e.with(map[string]any{"workload": workloadInfo, "cnf": map[string]any{"jkt": "thumb"}}),
		"key-bound user token":       e.with(map[string]any{"cnf": map[string]any{"jkt": "thumb"}}),
		"delegated and workload":     e.with(map[string]any{"act": delegatedAct, "workload": workloadInfo}),
		"act of another kind":        e.with(map[string]any{"act": map[string]any{"kind": "user", "sub": "x"}}),
		"delegated without actor":    e.with(map[string]any{"act": map[string]any{"kind": "agent"}}),
		"delegated with empty actor": e.with(map[string]any{"act": map[string]any{"kind": "agent", "sub": ""}}),
		"actor not a string":         e.with(map[string]any{"act": map[string]any{"kind": "agent", "sub": 7}}),
		"workload missing a part":    e.with(map[string]any{"workload": map[string]any{"iss": "i", "sub": "s"}}),
		"null act is not absent":     e.with(map[string]any{"act": map[string]any(nil)}),
	}

	for name, c := range rejected {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := e.v.Verify(context.Background(), e.sign(c))
			wantCode(t, err, core.CodeUnauthenticated)
		})
	}
}

func TestVerifyRejectsClaims(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	now := e.clock.Now().Unix()

	cases := map[string]map[string]any{
		"unregistered issuer":      e.with(map[string]any{"iss": "https://evil.test"}),
		"issuer with trailing /":   e.with(map[string]any{"iss": issuerA + "/"}),
		"issuer not a string":      e.with(map[string]any{"iss": 1}),
		"no audience":              e.with(map[string]any{"aud": nil}),
		"other audience":           e.with(map[string]any{"aud": "https://other.test"}),
		"audience list without us": e.with(map[string]any{"aud": []string{"x", "y"}}),
		"audience prefix":          e.with(map[string]any{"aud": testAudience + "/"}),
		"expired":                  e.with(map[string]any{"iat": now - 400, "exp": now - 61}),
		"issued in the future":     e.with(map[string]any{"iat": now + 61, "exp": now + 300}),
		"not valid yet":            e.with(map[string]any{"nbf": now + 61}),
		"lifetime too long":        e.with(map[string]any{"exp": now + 3601}),
		"exp equals iat":           e.with(map[string]any{"exp": now}),
		"exp before iat":           e.with(map[string]any{"iat": now, "exp": now - 1}),
		"no iat":                   e.with(map[string]any{"iat": nil}),
		"no exp":                   e.with(map[string]any{"exp": nil}),
		"exp a string":             e.with(map[string]any{"exp": "soon"}),
		"nbf a string":             e.with(map[string]any{"nbf": "now"}),
		"no partition":             e.with(map[string]any{"project_id": nil}),
		"empty partition":          e.with(map[string]any{"project_id": ""}),
		"partition not a string":   e.with(map[string]any{"project_id": 42}),
		"partition a list":         e.with(map[string]any{"project_id": []string{"team-a"}}),
		"empty subject":            e.with(map[string]any{"sub": ""}),
		"subject not a string":     e.with(map[string]any{"sub": 12345}),
		"attribute of wrong type":  e.with(map[string]any{"departments": "eng"}),
		"attribute set of numbers": e.with(map[string]any{"departments": []any{"eng", 3}}),
		"string attribute a list":  e.with(map[string]any{"level": []string{"l5"}}),
		"aws tag an object":        e.with(map[string]any{"tier": map[string]any{"a": 1}}),
		"aws tag a list":           e.with(map[string]any{"tier": []string{"gold"}}),
		"aws tag too long":         e.with(map[string]any{"tier": strings.Repeat("x", 257)}),
		"scope not a string":       e.with(map[string]any{"scope": 5}),
		"literal dotted cnf.jkt":   e.with(map[string]any{"cnf.jkt": "thumb"}),
		"present but null at_hash": e.with(map[string]any{"at_hash": map[string]any(nil)}),
		"oversized token":          e.with(map[string]any{"pad": strings.Repeat("x", maxTokenBytes)}),
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := e.v.Verify(context.Background(), e.sign(c))
			wantCode(t, err, core.CodeUnauthenticated)
		})
	}

	// The boundaries on the accepting side of the same checks.
	for name, c := range map[string]map[string]any{
		"expired within skew":    e.with(map[string]any{"iat": now - 300, "exp": now - 59}),
		"issued within skew":     e.with(map[string]any{"iat": now + 59, "exp": now + 300}),
		"nbf within skew":        e.with(map[string]any{"nbf": now + 59}),
		"lifetime at the bound":  e.with(map[string]any{"exp": now + 3600}),
		"audience in a list":     e.with(map[string]any{"aud": []string{"x", testAudience}}),
		"no jti":                 e.with(map[string]any{"jti": nil}),
		"null optional claims":   e.with(map[string]any{"departments": []string(nil), "tier": map[string]any(nil)}),
		"scope as a list":        e.with(map[string]any{"scope": []string{"box:use"}}),
		"numeric and bool tags":  e.with(map[string]any{"tier": 3}),
		"aws tag at the maximum": e.with(map[string]any{"tier": strings.Repeat("x", 256)}),
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			t.Parallel()

			_, err := e.v.Verify(context.Background(), e.sign(c))
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func TestVerifyRejectsForgery(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	good := e.sign(e.base())
	parts := strings.Split(good, ".")
	other := &signingKey{kid: "k1", priv: newKey(t, "k1").priv}

	payload := `{"iss":"` + issuerA + `","aud":"` + testAudience + `","sub":"u","project_id":"team-a"}`

	cases := map[string]string{
		"empty":                     "",
		"not a jwt":                 "hello",
		"two segments":              parts[0] + "." + parts[1],
		"alg none":                  b64(`{"alg":"none"}`) + "." + b64(payload) + ".",
		"alg HS256":                 b64(`{"alg":"HS256","kid":"k1"}`) + "." + b64(payload) + "." + b64("0123456789abcdef0123456789abcdef"),
		"registered kid, other key": signWith(t, other, e.base(), nil),
		"unregistered algorithm":    b64(`{"alg":"ES384","kid":"k1"}`) + "." + parts[1] + "." + parts[2],
		"payload swapped":           parts[0] + "." + b64(strings.Replace(payload, `"u"`, `"admin"`, 1)) + "." + parts[2],
		"signature truncated":       parts[0] + "." + parts[1] + "." + parts[2][:10],
		"unknown kid":               signWith(t, &signingKey{kid: "nope", priv: e.key.priv}, e.base(), nil),
		"WAG assertion": signWith(t, e.key, e.base(),
			(&jose.SignerOptions{}).WithType("oauth-wag+jwt")),
		"WAG assertion, media type form": signWith(t, e.key, e.base(),
			(&jose.SignerOptions{}).WithType("application/OAuth-WAG+JWT")),
	}

	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := e.v.Verify(context.Background(), token)
			wantCode(t, err, core.CodeUnauthenticated)
		})
	}

	// A token without kid is tried against the registered keys only.
	_, err := e.v.Verify(context.Background(), signWith(t, &signingKey{priv: e.key.priv}, e.base(), nil))
	if err != nil {
		t.Fatalf("a kid-less token of the registered key: %v", err)
	}

	_, err = e.v.Verify(context.Background(), signWith(t, &signingKey{priv: other.priv}, e.base(), nil))
	wantCode(t, err, core.CodeUnauthenticated)
}

// A token header naming another key source is never followed.
func TestTokenHeaderNeverSelectsKeys(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	attacker := newKey(t, "k1")
	attackerSrv := newKeyServer(t, issuerA, attacker)

	for name, opts := range map[string]*jose.SignerOptions{
		"jku": (&jose.SignerOptions{}).WithHeader("jku", attackerSrv.URL+"/jwks"),
		"x5u": (&jose.SignerOptions{}).WithHeader("x5u", attackerSrv.URL+"/jwks"),
		"jwk": {EmbedJWK: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			key := attacker
			if opts.EmbedJWK {
				// go-jose embeds the public key only when no key ID is given.
				key = &signingKey{priv: attacker.priv}
			}

			_, err := e.v.Verify(context.Background(), signWith(t, key, e.base(), opts))
			wantCode(t, err, core.CodeUnauthenticated)
		})
	}

	t.Cleanup(func() {
		if n := attackerSrv.hits.Load(); n != 0 {
			t.Errorf("the key source named by a token header was fetched %d times", n)
		}
	})
}

func TestAccessTokenTypRule(t *testing.T) {
	t.Parallel()

	e := newEnv(t, func(ic *config.Issuer) {
		ic.AccessToken = config.TokenRule{
			Typ:      []string{"at+jwt"},
			Required: []string{"client_id"},
			Equals:   map[string]string{"token_use": "access"},
		}
	})

	good := e.with(map[string]any{"client_id": "c1", "token_use": "access"})

	for typ, ok := range map[string]bool{
		"at+jwt": true, "application/at+jwt": true, "AT+JWT": true, "JWT": false, "": false,
	} {
		opts := &jose.SignerOptions{}
		if typ != "" {
			opts.WithType(jose.ContentType(typ))
		}

		_, err := e.v.Verify(context.Background(), signWith(t, e.key, good, opts))
		if (err == nil) != ok {
			t.Errorf("typ %q: err %v, want accepted %v", typ, err, ok)
		}
	}

	at := (&jose.SignerOptions{}).WithType("at+jwt")

	for name, c := range map[string]map[string]any{
		"required claim missing": e.with(map[string]any{"token_use": "access"}),
		"required claim empty":   e.with(map[string]any{"client_id": "", "token_use": "access"}),
		"equals mismatch":        e.with(map[string]any{"client_id": "c1", "token_use": "id"}),
		"equals missing":         e.with(map[string]any{"client_id": "c1"}),
	} {
		_, err := e.v.Verify(context.Background(), signWith(t, e.key, c, at))
		if !core.IsCode(err, core.CodeUnauthenticated) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestClaimMapping(t *testing.T) {
	t.Parallel()

	e := newEnv(t, func(ic *config.Issuer) {
		ic.Partition = []string{"tenant.org", "project_id"}
		ic.QuotaKey = nil
	})

	// A top-level claim with the literal dotted name wins over the nested path.
	p := e.mustVerify(e.with(map[string]any{
		"tenant.org":  "literal",
		"tenant":      map[string]any{"org": "nested"},
		"departments": []string{"eng", "ops", "eng"},
		"level":       "l5",
		"tier":        true,
	}))

	if p.Partition[0] != "literal" || p.Partition[1] != "team-a" {
		t.Fatalf("partition %v", p.Partition)
	}

	if d := p.Attributes["dept"]; !d.IsSet || len(d.Set) != 2 || d.Set[0] != "eng" || d.Set[1] != "ops" {
		t.Fatalf("dept %+v", d)
	}

	if l := p.Attributes["level"]; l.IsSet || l.String != "l5" {
		t.Fatalf("level %+v", l)
	}

	if p.AWSTags["Tier"] != "true" {
		t.Fatalf("aws tags %v", p.AWSTags)
	}

	nested := e.mustVerify(e.with(map[string]any{"tenant": map[string]any{"org": "nested"}}))
	if nested.Partition[0] != "nested" {
		t.Fatalf("partition %v", nested.Partition)
	}

	if _, has := nested.Attributes["dept"]; has || len(nested.AWSTags) != 1 {
		t.Fatalf("absent claims must omit their tags: %v %v", nested.Attributes, nested.AWSTags)
	}

	// Without a quota mapping usage is metered by the partition.
	if p.QuotaKey == nested.QuotaKey || nested.QuotaKey != quotaKey(issuerA, []string{"nested", "team-a"}, nil) {
		t.Fatalf("quota keys %q %q", p.QuotaKey, nested.QuotaKey)
	}

	_, err := e.v.Verify(context.Background(), e.sign(e.with(map[string]any{"tenant": "flat"})))
	wantCode(t, err, core.CodeUnauthenticated)
}

func TestExactlyOneKind(t *testing.T) {
	t.Parallel()

	ic := issuerConfig("a", issuerA)
	ic.PrincipalKinds = map[string]config.KindRule{
		config.KindUser:     {Required: []string{"sub"}},
		config.KindWorkload: {Required: []string{"client_id"}},
	}

	kind, err := classify(&ic, claims{"sub": "u"})
	if err != nil || kind != core.KindUser {
		t.Fatalf("kind %q err %v", kind, err)
	}

	_, err = classify(&ic, claims{"sub": "u", "client_id": "c"})
	if err == nil {
		t.Fatal("a token matching two kinds must be rejected")
	}

	_, err = classify(&ic, claims{"other": "x"})
	if err == nil {
		t.Fatal("a token matching no kind must be rejected")
	}
}

func TestRevocationAndStore(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	ctx := context.Background()

	one := e.sign(e.with(map[string]any{"jti": "one"}))
	two := e.sign(e.with(map[string]any{"jti": "two"}))
	otherUser := e.sign(e.with(map[string]any{"sub": "u_other", "jti": "three"}))

	p, err := e.v.Verify(ctx, one)
	if err != nil {
		t.Fatal(err)
	}

	err = e.store.Revoke(ctx, TokenRevocationKey(p.TokenID), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.v.Verify(ctx, one)
	wantCode(t, err, core.CodeUnauthenticated)

	if _, err = e.v.Verify(ctx, two); err != nil {
		t.Fatalf("another token of the same subject: %v", err)
	}

	err = e.store.Revoke(ctx, SubjectRevocationKey(issuerA, []string{"team-a"}, "u_8f3k2"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.v.Verify(ctx, two)
	wantCode(t, err, core.CodeUnauthenticated)

	// The subject is revoked for every kind and actor.
	_, err = e.v.Verify(ctx, e.sign(e.with(map[string]any{"jti": "four", "act": delegatedAct})))
	wantCode(t, err, core.CodeUnauthenticated)

	if _, err = e.v.Verify(ctx, otherUser); err != nil {
		t.Fatalf("another subject: %v", err)
	}

	e.store.Fail = true

	_, err = e.v.Verify(ctx, otherUser)
	wantCode(t, err, core.CodeUnavailable)

	// A bad credential is still 401 when the store is down: it never
	// reaches the revocation list.
	_, err = e.v.Verify(ctx, e.sign(e.with(map[string]any{"aud": "x"})))
	wantCode(t, err, core.CodeUnauthenticated)
}

func TestTokenID(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)

	a := e.sign(e.with(map[string]any{"jti": nil}))
	b := e.sign(e.with(map[string]any{"jti": nil, "sub": "u2"}))

	pa1, pa2, pb := e.mustVerifyRaw(a), e.mustVerifyRaw(a), e.mustVerifyRaw(b)
	if pa1.TokenID != pa2.TokenID || pa1.TokenID == pb.TokenID {
		t.Fatal("a token without jti is identified by the digest of the token")
	}

	if strings.Contains(a, pa1.TokenID) || len(pa1.TokenID) != 64 {
		t.Fatalf("token id %q", pa1.TokenID)
	}

	if TokenID(issuerA, "j") == TokenID(issuerB, "j") {
		t.Fatal("the token id must depend on the issuer")
	}
}

// TestTokenHash: the principal carries the hash of the access token exactly
// as the request sent it, in the "ath" form of RFC 9449 §4.2. It is what a
// workspace grant names its token by.
func TestTokenHash(t *testing.T) {
	t.Parallel()

	// The test vector of the grant contract.
	if got := TokenHash("example.delegated-token.not-real"); got != "Dqqct3i0d1FQZ70aKPui9ayjHZJFJzKyc6B02ks_R98" {
		t.Fatalf("TokenHash of the contract's vector = %s", got)
	}

	e := newEnv(t, nil)
	a := e.sign(e.with(map[string]any{"jti": "a"}))
	b := e.sign(e.with(map[string]any{"jti": "b"}))
	pa, pb := e.mustVerifyRaw(a), e.mustVerifyRaw(b)

	if pa.TokenHash != TokenHash(a) || pb.TokenHash != TokenHash(b) || pa.TokenHash == pb.TokenHash ||
		len(pa.TokenHash) != 43 {
		t.Fatalf("token hashes %q, %q", pa.TokenHash, pb.TokenHash)
	}
}

func (e *env) mustVerifyRaw(token string) *core.Principal {
	e.t.Helper()

	p, err := e.v.Verify(context.Background(), token)
	if err != nil {
		e.t.Fatal(err)
	}

	return p
}

// The reason kept for logs names claims and never carries the token or a
// claim value.
func TestErrorsCarryNoSecrets(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)

	secret := "s3cr3t-subject-value"
	token := e.sign(e.with(map[string]any{"sub": secret, "project_id": 9, "departments": secret}))

	_, err := e.v.Verify(context.Background(), token)
	wantCode(t, err, core.CodeUnauthenticated)

	text := err.Error() + core.AsError(err).Message
	if strings.Contains(text, secret) || strings.Contains(text, token) || strings.Contains(text, token[:20]) {
		t.Fatalf("the error leaks a claim value or the token: %s", text)
	}
}
