package admin_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-jose/go-jose/v4"
	"github.com/redis/rueidis"

	"github.com/aws300/agentbox/backend/internal/admin"
	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/identity"
	"github.com/aws300/agentbox/backend/internal/state"
)

const (
	issuerURL = "https://auth.example.com"
	audience  = "https://agentbox.example.com"
)

// env is a token verifier on a Redis store, with an issuer whose tokens the
// test can sign: what a running server has.
type env struct {
	t        *testing.T
	cfg      *config.Config
	store    core.Store
	verifier *identity.Verifier
	key      *ecdsa.PrivateKey
}

func newEnv(t *testing.T) *env {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"},
		}})
	}))
	t.Cleanup(jwks.Close)

	client, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{miniredis.RunT(t).Addr()},
		DisableCache: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(client.Close)

	e := &env{t: t, key: key, store: state.NewRedis(client)}
	e.cfg = &config.Config{
		Server: config.Server{PublicURL: audience},
		Issuers: []config.Issuer{{
			Name:        "corp",
			Issuer:      issuerURL,
			JWKS:        jwks.URL,
			Algorithms:  []string{"ES256"},
			MaxTokenTTL: config.Duration(2 * time.Hour),
			Partition:   []string{"org", "project"},
			Owner:       config.Owner{Subject: "sub", Actor: "act.sub"},
			PrincipalKinds: map[string]config.KindRule{
				config.KindUser: {Absent: []string{"act"}},
				config.KindDelegated: {
					Equals: map[string]string{"act.kind": "agent"}, Required: []string{"act.sub"},
				},
			},
		}},
	}

	e.verifier, err = identity.New(context.Background(), e.cfg, e.store)
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// token signs an access token with the given claims over the defaults.
func (e *env) token(set map[string]any) string {
	e.t.Helper()

	now := time.Now().Unix()
	claims := map[string]any{
		"iss": issuerURL, "aud": audience, "sub": "alice", "org": "acme", "project": "p1",
		"scope": "box:use", "iat": now, "exp": now + 300, "jti": "jti-1",
	}

	for k, v := range set {
		claims[k] = v
	}

	signer, err := jose.NewSigner(jose.SigningKey{
		Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: e.key, KeyID: "k1"},
	}, nil)
	if err != nil {
		e.t.Fatal(err)
	}

	payload, err := json.Marshal(claims)
	if err != nil {
		e.t.Fatal(err)
	}

	sig, err := signer.Sign(payload)
	if err != nil {
		e.t.Fatal(err)
	}

	out, err := sig.CompactSerialize()
	if err != nil {
		e.t.Fatal(err)
	}

	return out
}

// accepted reports whether the verifier accepts the token; a refusal must be
// the 401 of a revoked token, not a failure of the test's own setup.
func (e *env) accepted(token string) bool {
	e.t.Helper()

	_, err := e.verifier.Verify(context.Background(), token)
	if err != nil && !core.IsCode(err, core.CodeUnauthenticated) {
		e.t.Fatalf("verify: %v", err)
	}

	return err == nil
}

// run parses and runs a subcommand against the environment's store.
func (e *env) run(args ...string) (string, error) {
	e.t.Helper()

	cmd, err := admin.Parse(args[0], args[1:], io.Discard)
	if err != nil {
		return "", err
	}

	var out bytes.Buffer

	err = cmd.Run(context.Background(), e.cfg, e.store, true, &out)

	return out.String(), err
}

func TestRevokeTokenIsSeenByTheVerifier(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	first, second := e.token(nil), e.token(map[string]any{"jti": "jti-2"})

	if !e.accepted(first) || !e.accepted(second) {
		t.Fatal("the tokens are not valid before any revocation")
	}

	out, err := e.run(admin.RevokeToken, "--issuer", "corp", "--jti", "jti-1")
	if err != nil {
		t.Fatal(err)
	}

	// The key written is the one the verifier reads.
	tokenID := identity.TokenID(issuerURL, "jti-1")

	revoked, err := e.store.Revoked(context.Background(), identity.TokenRevocationKey(tokenID))
	if err != nil || !revoked {
		t.Fatalf("identity.TokenRevocationKey is not revoked (%v)", err)
	}

	// Default ttl: the issuer's max_token_ttl (2h here) and a margin.
	if !strings.Contains(out, tokenID) || !strings.Contains(out, "for 2h5m0s") || strings.Contains(out, "jti-1") {
		t.Fatalf("output = %q", out)
	}

	if e.accepted(first) {
		t.Fatal("the revoked token is still accepted")
	}

	if !e.accepted(second) {
		t.Fatal("another token of the same subject was refused")
	}

	// The issuer may be given by its URL, and a token by the token_id of an
	// audit record.
	third := e.token(map[string]any{"jti": "jti-3"})

	_, err = e.run(admin.RevokeToken, "--issuer", issuerURL, "--jti", "jti-2", "--ttl", "10m")
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.run(admin.RevokeToken, "--token-id", identity.TokenID(issuerURL, "jti-3"))
	if err != nil {
		t.Fatal(err)
	}

	if e.accepted(second) || e.accepted(third) {
		t.Fatal("a token revoked by issuer URL or by token id is still accepted")
	}
}

func TestRevokeSubjectIsSeenByTheVerifier(t *testing.T) {
	t.Parallel()

	e := newEnv(t)

	alice := e.token(nil)
	agentForAlice := e.token(map[string]any{"jti": "jti-a", "act": map[string]any{"kind": "agent", "sub": "bot"}})
	otherProject := e.token(map[string]any{"jti": "jti-p", "project": "p2"})
	bob := e.token(map[string]any{"jti": "jti-b", "sub": "bob"})

	for _, tok := range []string{alice, agentForAlice, otherProject, bob} {
		if !e.accepted(tok) {
			t.Fatal("a token is not valid before any revocation")
		}
	}

	out, err := e.run(admin.RevokeSubject,
		"--issuer", "corp", "--partition", "acme", "--partition", "p1", "--subject", "alice", "--ttl", "720h")
	if err != nil {
		t.Fatal(err)
	}

	key := identity.SubjectRevocationKey(issuerURL, []string{"acme", "p1"}, "alice")

	revoked, err := e.store.Revoked(context.Background(), key)
	if err != nil || !revoked {
		t.Fatalf("identity.SubjectRevocationKey is not revoked (%v)", err)
	}

	if strings.Contains(out, "alice") || !strings.Contains(out, "720h") {
		t.Fatalf("output = %q", out)
	}

	// Every token of the subject in that partition, old or new, direct or
	// through an agent; nobody else's.
	if e.accepted(alice) || e.accepted(agentForAlice) || e.accepted(e.token(map[string]any{"jti": "jti-new"})) {
		t.Fatal("a token of the revoked subject is still accepted")
	}

	if !e.accepted(otherProject) || !e.accepted(bob) {
		t.Fatal("a token of another partition or subject was refused")
	}
}

func TestNothingIsWrittenWhenTheCommandCannotWork(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	ctx := context.Background()

	// The in-memory store: the revocation would revoke nothing.
	memory := state.NewMemory()

	cmd, err := admin.Parse(admin.RevokeToken, []string{"--issuer", "corp", "--jti", "jti-1"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	err = cmd.Run(ctx, e.cfg, memory, false, io.Discard)
	if !errors.Is(err, admin.ErrMemoryStore) {
		t.Fatalf("err = %v, want ErrMemoryStore", err)
	}

	key := identity.TokenRevocationKey(identity.TokenID(issuerURL, "jti-1"))
	if revoked, _ := memory.Revoked(ctx, key); revoked {
		t.Fatal("the refused command wrote to the store")
	}

	// An issuer that is not configured, and a partition that does not fit.
	for name, args := range map[string][]string{
		"unknown issuer": {admin.RevokeToken, "--issuer", "https://evil.example.com", "--jti", "jti-1"},
		"unknown issuer of a subject": {
			admin.RevokeSubject, "--issuer", "nope", "--partition", "acme", "--partition", "p1",
			"--subject", "alice", "--ttl", "1h",
		},
		"too few partition values": {
			admin.RevokeSubject, "--issuer", "corp", "--partition", "acme", "--subject", "alice", "--ttl", "1h",
		},
	} {
		_, err := e.run(args...)
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	if !e.accepted(e.token(nil)) {
		t.Fatal("a refused command revoked something")
	}
}

func TestParseRefusesIncompleteCommands(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"unknown subcommand":       {"revoke-everything"},
		"token without jti":        {admin.RevokeToken, "--issuer", "corp"},
		"token without issuer":     {admin.RevokeToken, "--jti", "x"},
		"token id and jti":         {admin.RevokeToken, "--token-id", strings.Repeat("ab", 32), "--jti", "x"},
		"token id that is not one": {admin.RevokeToken, "--token-id", "jti-1"},
		"negative ttl":             {admin.RevokeToken, "--issuer", "corp", "--jti", "x", "--ttl", "-1h"},
		"subject without ttl":      {admin.RevokeSubject, "--issuer", "corp", "--partition", "a", "--subject", "s"},
		"subject without partition": {
			admin.RevokeSubject, "--issuer", "corp", "--subject", "s", "--ttl", "1h",
		},
		"subject without subject": {admin.RevokeSubject, "--issuer", "corp", "--partition", "a", "--ttl", "1h"},
		"empty partition value": {
			admin.RevokeSubject, "--issuer", "corp", "--partition", "", "--subject", "s", "--ttl", "1h",
		},
		"unknown flag":      {admin.RevokeToken, "--issuer", "corp", "--jti", "x", "--force"},
		"stray argument":    {admin.RevokeToken, "--issuer", "corp", "--jti", "x", "now"},
		"subject flag on a": {admin.RevokeToken, "--issuer", "corp", "--jti", "x", "--subject", "s"},
	} {
		_, err := admin.Parse(args[0], args[1:], io.Discard)
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	var help bytes.Buffer

	_, err := admin.Parse(admin.RevokeSubject, []string{"-h"}, &help)
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(help.String(), "revoke-subject") {
		t.Fatalf("-h: err = %v, output %q", err, help.String())
	}
}
