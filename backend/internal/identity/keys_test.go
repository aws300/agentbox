package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

func TestOwnerKeys(t *testing.T) {
	t.Parallel()

	keyA, keyB := newKey(t, "ka"), newKey(t, "kb")
	srvA, srvB := newKeyServer(t, issuerA, keyA), newKeyServer(t, issuerB, keyB)

	a := issuerConfig("a", issuerA)
	a.Discovery = srvA.URL + "/.well-known/openid-configuration"
	b := issuerConfig("b", issuerB)
	b.JWKS = srvB.URL + "/jwks"

	clk := &clock{now: time.Unix(1_797_340_000, 0)}
	cfg := &config.Config{Server: config.Server{PublicURL: testAudience}, Issuers: []config.Issuer{a, b}}

	v, err := New(context.Background(), cfg, coretest.NewStore(), WithClock(clk.Now))
	if err != nil {
		t.Fatal(err)
	}

	verify := func(key *signingKey, iss string, set map[string]any) *core.Principal {
		t.Helper()

		c := map[string]any{
			"iss": iss, "aud": testAudience, "sub": "u1", "project_id": "p1",
			"iat": clk.Now().Unix(), "exp": clk.Now().Unix() + 60,
		}
		for k, val := range set {
			c[k] = val
		}

		p, verifyErr := v.Verify(context.Background(), signWith(t, key, c, nil))
		if verifyErr != nil {
			t.Fatal(verifyErr)
		}

		return p
	}

	act := func(sub string) map[string]any {
		return map[string]any{"act": map[string]any{"kind": "agent", "sub": sub}}
	}

	// Two issuers, the same project id and subject.
	userA, userB := verify(keyA, issuerA, nil), verify(keyB, issuerB, nil)
	if userA.OwnerKey == userB.OwnerKey || userA.UserKey == userB.UserKey || userA.QuotaKey == userB.QuotaKey {
		t.Fatal("two issuers with the same project and subject must not share keys")
	}

	// A key of issuer B does not verify a token claiming issuer A.
	_, err = v.Verify(context.Background(), signWith(t, keyB, map[string]any{
		"iss": issuerA, "aud": testAudience, "sub": "u1", "project_id": "p1",
		"iat": clk.Now().Unix(), "exp": clk.Now().Unix() + 60,
	}, nil))
	wantCode(t, err, core.CodeUnauthenticated)

	// Rotating the delegated actor changes the owner key, not the user key.
	agent1, agent2 := verify(keyA, issuerA, act("agent-1")), verify(keyA, issuerA, act("agent-2"))
	if agent1.OwnerKey == agent2.OwnerKey {
		t.Fatal("another actor must be another owner")
	}

	if agent1.UserKey != agent2.UserKey || agent1.UserKey != userA.UserKey {
		t.Fatal("the user key must not depend on the actor")
	}

	if agent1.OwnerKey == userA.OwnerKey {
		t.Fatal("a user and an agent acting for that user are different owners")
	}

	if again := verify(keyA, issuerA, act("agent-1")); again.OwnerKey != agent1.OwnerKey {
		t.Fatal("the owner key must be stable")
	}

	// A workload with the same subject string is not the user.
	wl := verify(keyA, issuerA, map[string]any{"workload": workloadInfo})
	if wl.OwnerKey == userA.OwnerKey || wl.UserKey != "" {
		t.Fatalf("workload keys: %+v", wl)
	}

	if other := verify(keyA, issuerA, map[string]any{"project_id": "p2"}); other.OwnerKey == userA.OwnerKey {
		t.Fatal("another partition must be another owner")
	}
}

// No two different tuples share a digest, wherever the boundaries between
// their values fall.
func TestDigestEncodingIsInjective(t *testing.T) {
	t.Parallel()

	type in struct {
		iss       string
		partition []string
		kind      core.Kind
		sub       string
		actor     string
	}

	tuples := []in{
		{"i", []string{"a", "b"}, core.KindUser, "s", ""},
		{"i", []string{"ab"}, core.KindUser, "s", ""},
		{"i", []string{"a"}, core.KindUser, "bs", ""},
		{"ia", []string{"b"}, core.KindUser, "s", ""},
		{"i", []string{"a", "b", ""}, core.KindUser, "s", ""},
		{"i", []string{"a", "b"}, core.KindDelegated, "s", "x"},
		{"i", []string{"a", "b"}, core.KindDelegated, "sx", ""},
		{"i", []string{"a", "b"}, core.KindDelegated, "s", "Z"},
		{"i", []string{"a", "b"}, core.KindWorkload, "s", ""},
		{"i", []string{"a", "b\x00"}, core.KindUser, "s", ""},
		{"i", []string{"a"}, core.KindUser, "b\x00s", ""},
	}

	seen := map[string]int{}

	for i, x := range tuples {
		k := OwnerKey(x.iss, x.partition, x.kind, x.sub, x.actor)
		if j, dup := seen[k]; dup {
			t.Fatalf("tuples %d and %d collide", i, j)
		}

		seen[k] = i
	}

	if UserKey("i", []string{"a"}, "s") == OwnerKey("i", []string{"a"}, core.KindUser, "s", "") {
		t.Fatal("the user key and the owner key are different domains")
	}

	if UserKey("i", []string{"a", "b"}, "s") == UserKey("i", []string{"a"}, "bs") {
		t.Fatal("user keys collide")
	}

	sub := SubjectRevocationKey("i", []string{"a"}, "secret-subject")
	if strings.Contains(sub, "secret-subject") || sub == SubjectRevocationKey("i", []string{"a"}, "other") {
		t.Fatalf("subject revocation key %q", sub)
	}
}

func TestUnknownKidRefreshIsRateLimited(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil, WithMinRefreshInterval(time.Minute))
	ctx := context.Background()
	start := e.srv.hits.Load()

	if start != 1 {
		t.Fatalf("startup fetched the key set %d times", start)
	}

	next := newKey(t, "k2")
	rotated := func() string {
		return signWith(t, next, e.base(), nil)
	}

	// A flood of unknown key IDs inside the interval reaches the issuer
	// at most once (the startup fetch was less than the interval ago).
	for range 50 {
		_, err := e.v.Verify(ctx, rotated())
		wantCode(t, err, core.CodeUnauthenticated)
	}

	if got := e.srv.hits.Load(); got != start {
		t.Fatalf("%d fetches inside the minimum interval", got-start)
	}

	// The issuer rotates. Still inside the interval: not fetched.
	e.srv.setKeys(e.key, next)

	_, err := e.v.Verify(ctx, rotated())
	wantCode(t, err, core.CodeUnauthenticated)

	// After the interval one fetch picks the new key up.
	e.clock.Add(61 * time.Second)

	for range 20 {
		if _, err = e.v.Verify(ctx, rotated()); err != nil {
			t.Fatal(err)
		}

		_, err = e.v.Verify(ctx, signWith(t, &signingKey{kid: "bogus", priv: next.priv}, e.base(), nil))
		wantCode(t, err, core.CodeUnauthenticated)
	}

	if got := e.srv.hits.Load(); got != start+1 {
		t.Fatalf("%d fetches after the interval, want 1", got-start)
	}

	// A known kid with a bad signature never triggers a fetch.
	e.clock.Add(61 * time.Second)

	_, err = e.v.Verify(ctx, signWith(t, &signingKey{kid: "k1", priv: next.priv}, e.base(), nil))
	wantCode(t, err, core.CodeUnauthenticated)

	if got := e.srv.hits.Load(); got != start+1 {
		t.Fatalf("a bad signature under a known kid fetched the keys")
	}
}

func TestKeysUnavailableIsNeverAcceptance(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil, WithMinRefreshInterval(time.Minute), WithKeyLifetime(15*time.Minute, time.Hour))
	ctx := context.Background()

	e.srv.down.Store(true)
	e.clock.Add(2 * time.Minute)

	// The cached key still verifies while the issuer is down.
	if _, err := e.v.Verify(ctx, e.sign(e.base())); err != nil {
		t.Fatal(err)
	}

	// An unknown kid needs the issuer: 503, not 401 and not acceptance.
	unknown := &signingKey{kid: "k9", priv: e.key.priv}

	_, err := e.v.Verify(ctx, signWith(t, unknown, e.base(), nil))
	wantCode(t, err, core.CodeUnavailable)

	// Inside the minimum interval the last failure is reported, unfetched.
	hits := e.srv.hits.Load()

	_, err = e.v.Verify(ctx, signWith(t, unknown, e.base(), nil))
	wantCode(t, err, core.CodeUnavailable)

	if e.srv.hits.Load() != hits {
		t.Fatal("a failed fetch must be rate limited too")
	}

	// Past the soft lifetime the cached keys are still used ...
	e.clock.Add(20 * time.Minute)

	if _, err = e.v.Verify(ctx, e.sign(e.base())); err != nil {
		t.Fatal(err)
	}

	// ... and past the hard one they are not.
	e.clock.Add(time.Hour)

	_, err = e.v.Verify(ctx, e.sign(e.base()))
	wantCode(t, err, core.CodeUnavailable)

	// The issuer is back.
	e.srv.down.Store(false)
	e.clock.Add(2 * time.Minute)

	if _, err = e.v.Verify(ctx, e.sign(e.base())); err != nil {
		t.Fatal(err)
	}
}

// A key removed by the issuer stops verifying after the next refresh.
func TestWithdrawnKeyStopsVerifying(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	e.srv.setKeys(newKey(t, "k2"))
	e.clock.Add(16 * time.Minute)

	_, err := e.v.Verify(context.Background(), e.sign(e.base()))
	wantCode(t, err, core.CodeUnauthenticated)
}

func TestStartupFailsClosed(t *testing.T) {
	t.Parallel()

	key := newKey(t, "k1")
	good := newKeyServer(t, issuerA, key)

	down := newKeyServer(t, issuerA, key)
	down.down.Store(true)

	wrongIssuer := newKeyServer(t, "https://someone-else.test", key)
	noKeys := newKeyServer(t, issuerA)

	redirect := httptest.NewServer(http.RedirectHandler(good.URL+"/jwks", http.StatusFound))
	t.Cleanup(redirect.Close)

	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"pad": strings.Repeat("x", maxDocument)})
	}))
	t.Cleanup(huge.Close)

	weak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A symmetric key and an encryption key are not signing keys.
		_, _ = w.Write([]byte(`{"keys":[{"kty":"oct","kid":"k1","k":"c2VjcmV0"},` +
			`{"kty":"EC","use":"enc","kid":"k2","crv":"P-256",` +
			`"x":"f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU","y":"x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0"}]}`))
	}))
	t.Cleanup(weak.Close)

	const discovery = "/.well-known/openid-configuration"

	cases := map[string]func(*config.Issuer){
		"discovery unreachable":       func(ic *config.Issuer) { ic.Discovery = down.URL + discovery },
		"jwks unreachable":            func(ic *config.Issuer) { ic.JWKS = down.URL + "/jwks" },
		"discovery of another issuer": func(ic *config.Issuer) { ic.Discovery = wrongIssuer.URL + discovery },
		"empty key set":               func(ic *config.Issuer) { ic.JWKS = noKeys.URL + "/jwks" },
		"no usable key":               func(ic *config.Issuer) { ic.JWKS = weak.URL },
		"redirect":                    func(ic *config.Issuer) { ic.JWKS = redirect.URL },
		"oversized document":          func(ic *config.Issuer) { ic.JWKS = huge.URL },
		"plain http, not loopback":    func(ic *config.Issuer) { ic.JWKS = "http://issuer.example/jwks" },
		"both sources":                func(ic *config.Issuer) { ic.JWKS, ic.Discovery = good.URL+"/jwks", good.URL+discovery },
		"no source":                   func(*config.Issuer) {},
		"symmetric algorithm":         func(ic *config.Issuer) { ic.JWKS, ic.Algorithms = good.URL+"/jwks", []string{"HS256"} },
		"no partition":                func(ic *config.Issuer) { ic.JWKS, ic.Partition = good.URL+"/jwks", nil },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ic := issuerConfig("a", issuerA)
			mutate(&ic)

			cfg := &config.Config{Server: config.Server{PublicURL: testAudience}, Issuers: []config.Issuer{ic}}

			_, err := New(context.Background(), cfg, coretest.NewStore())
			if err == nil {
				t.Fatal("New must fail")
			}
		})
	}

	ic := issuerConfig("a", issuerA)
	ic.JWKS = good.URL + "/jwks"

	_, err := New(context.Background(), &config.Config{
		Server: config.Server{PublicURL: testAudience}, Issuers: []config.Issuer{ic},
	}, coretest.NewStore())
	if err != nil {
		t.Fatalf("the good issuer: %v", err)
	}
}

func TestCheckURL(t *testing.T) {
	t.Parallel()

	for raw, ok := range map[string]bool{
		"https://issuer.example/jwks":      true,
		"http://localhost:8080/jwks":       true,
		"http://127.0.0.1:8080/jwks":       true,
		"http://[::1]:8080/jwks":           true,
		"http://issuer.example/jwks":       false,
		"http://localhost.evil.test/jwks":  false,
		"file:///etc/passwd":               false,
		"https://user:pw@issuer.test/jwks": false,
		"/jwks":                            false,
		"":                                 false,
	} {
		if err := checkURL(raw); (err == nil) != ok {
			t.Errorf("%q: %v", raw, err)
		}
	}
}
