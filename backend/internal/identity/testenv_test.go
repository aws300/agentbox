package identity

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

const (
	testAudience = "https://agentbox.test"
	issuerA      = "https://a.issuer.test"
	issuerB      = "https://b.issuer.test"
)

// clock is a settable time source.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

// signingKey is a local key with its key ID.
type signingKey struct {
	kid  string
	priv *ecdsa.PrivateKey
}

func newKey(t *testing.T, kid string) *signingKey {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return &signingKey{kid: kid, priv: priv}
}

func (k *signingKey) public() jose.JSONWebKey {
	return jose.JSONWebKey{Key: &k.priv.PublicKey, KeyID: k.kid, Algorithm: "ES256", Use: "sig"}
}

// keyServer is an httptest issuer: a discovery document and a key set.
type keyServer struct {
	*httptest.Server

	issuer string
	hits   atomic.Int64
	down   atomic.Bool

	mu   sync.Mutex
	keys []jose.JSONWebKey
}

func newKeyServer(t *testing.T, issuer string, keys ...*signingKey) *keyServer {
	t.Helper()

	ks := &keyServer{issuer: issuer}
	ks.setKeys(keys...)

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		if ks.down.Load() {
			http.Error(w, "down", http.StatusBadGateway)

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": ks.issuer, "jwks_uri": ks.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		ks.hits.Add(1)

		if ks.down.Load() {
			http.Error(w, "down", http.StatusBadGateway)

			return
		}

		ks.mu.Lock()
		defer ks.mu.Unlock()

		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: ks.keys})
	})

	ks.Server = httptest.NewServer(mux)
	t.Cleanup(ks.Close)

	return ks
}

func (ks *keyServer) setKeys(keys ...*signingKey) {
	ks.mu.Lock()
	defer ks.mu.Unlock()

	ks.keys = nil
	for _, k := range keys {
		ks.keys = append(ks.keys, k.public())
	}
}

// issuerConfig is the mapping of docs/architecture.zh.md §5.4.
func issuerConfig(name, iss string) config.Issuer {
	return config.Issuer{
		Name:        name,
		Issuer:      iss,
		Algorithms:  []string{"ES256"},
		AccessToken: config.TokenRule{Absent: []string{"at_hash", "cnf.jkt"}},
		Partition:   []string{"project_id"},
		Owner:       config.Owner{Subject: "sub", Actor: "act.sub"},
		PrincipalKinds: map[string]config.KindRule{
			config.KindUser: {Absent: []string{"act", "workload"}},
			config.KindDelegated: {
				Equals: map[string]string{"act.kind": "agent"}, Required: []string{"act.sub"},
				Absent: []string{"workload"},
			},
			config.KindWorkload: {
				Required: []string{"workload.iss", "workload.sub", "workload.idp"}, Absent: []string{"act"},
			},
		},
		Attributes: map[string]config.Attribute{
			"dept":  {Claim: "departments", Type: "string_set"},
			"level": {Claim: "level", Type: "string"},
		},
		AWSTags:  map[string]string{"Project": "project_id", "Tier": "tier"},
		QuotaKey: []string{"project_id"},
	}
}

// env is one verifier with one issuer (A, through discovery) and its parts.
type env struct {
	t     *testing.T
	v     *Verifier
	clock *clock
	store *coretest.Store
	key   *signingKey
	srv   *keyServer
	cfg   *config.Config
}

func newEnv(t *testing.T, mutate func(*config.Issuer), opts ...Option) *env {
	t.Helper()

	e := &env{
		t:     t,
		clock: &clock{now: time.Unix(1_797_340_000, 0)},
		store: coretest.NewStore(),
		key:   newKey(t, "k1"),
	}
	e.srv = newKeyServer(t, issuerA, e.key)

	ic := issuerConfig("a", issuerA)
	ic.Discovery = e.srv.URL + "/.well-known/openid-configuration"

	if mutate != nil {
		mutate(&ic)
	}

	e.cfg = &config.Config{
		Server:  config.Server{PublicURL: testAudience},
		Issuers: []config.Issuer{ic},
	}

	v, err := New(context.Background(), e.cfg, e.store, append([]Option{WithClock(e.clock.Now)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	e.v = v

	return e
}

// base returns the claims of a user token of issuer A.
func (e *env) base() map[string]any {
	now := e.clock.Now().Unix()

	return map[string]any{
		"iss":        issuerA,
		"aud":        testAudience,
		"sub":        "u_8f3k2",
		"project_id": "team-a",
		"scope":      "box:use browser:use",
		"iat":        now,
		"exp":        now + 300,
		"jti":        "jti-1",
	}
}

// with returns base with the given claims set; a nil value deletes the claim.
func (e *env) with(set map[string]any) map[string]any {
	c := e.base()

	for k, val := range set {
		if val == nil {
			delete(c, k)
		} else {
			c[k] = val
		}
	}

	return c
}

func (e *env) sign(c map[string]any) string {
	e.t.Helper()

	return signWith(e.t, e.key, c, nil)
}

// signWith signs c with key. opts may set header fields.
func signWith(t *testing.T, key *signingKey, c map[string]any, opts *jose.SignerOptions) string {
	t.Helper()

	var signer any = key.priv
	if key.kid != "" {
		signer = jose.JSONWebKey{Key: key.priv, KeyID: key.kid}
	}

	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: signer}, opts)
	if err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := s.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}

	out, err := sig.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}

	return out
}

func (e *env) mustVerify(c map[string]any) *core.Principal {
	e.t.Helper()

	p, err := e.v.Verify(context.Background(), e.sign(c))
	if err != nil {
		e.t.Fatalf("Verify: %v", err)
	}

	return p
}

func wantCode(t *testing.T, err error, code core.Code) {
	t.Helper()

	if !core.IsCode(err, code) {
		t.Fatalf("got error %v, want code %d", err, code)
	}
}
