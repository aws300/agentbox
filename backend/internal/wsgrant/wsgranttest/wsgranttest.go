// Package wsgranttest is a signer of workspace grants for tests: a key, a
// JWKS address and grants built claim by claim, so that a test can also make
// the ones that must be refused. It stands in for the caller product that
// signs grants in a deployment.
package wsgranttest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// KeyID is the kid of the signer's key.
const KeyID = "test-key-1"

// Signer signs grants and serves its public key.
type Signer struct {
	// Issuer and Audience go into every grant.
	Issuer   string
	Audience string
	// URL is the JWKS address.
	URL string

	key *ecdsa.PrivateKey

	mu sync.Mutex
	// extra are further keys of the served set, as JWK objects.
	extra []map[string]any
	// status, when not 0, is what the JWKS address answers.
	status int
	// Fetches counts the requests to the JWKS address.
	Fetches atomic.Int64
}

// New starts a signer whose JWKS address is a local server.
func New(tb testing.TB, issuer, audience string) *Signer {
	tb.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}

	s := &Signer{Issuer: issuer, Audience: audience, key: key}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.Fetches.Add(1)

		s.mu.Lock()
		status, extra := s.status, s.extra
		s.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)

			return
		}

		keys := append([]map[string]any{JWK(&key.PublicKey, KeyID)}, extra...)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	tb.Cleanup(srv.Close)

	s.URL = srv.URL + "/.well-known/jwks.json"

	return s
}

// Fail makes the JWKS address answer status; 0 serves the keys again.
func (s *Signer) Fail(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.status = status
}

// AddKey adds a JWK object to the served set.
func (s *Signer) AddKey(jwk map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.extra = append(s.extra, jwk)
}

// JWK is the public key as a JWK object.
func JWK(pub *ecdsa.PublicKey, kid string) map[string]any {
	size := (pub.Curve.Params().BitSize + 7) / 8
	crv := "P-256"

	if size != 32 {
		crv = "P-384"
	}

	return map[string]any{
		"kty": "EC", "crv": crv, "alg": "ES256", "use": "sig", "kid": kid,
		"x": b64(pub.X.FillBytes(make([]byte, size))), "y": b64(pub.Y.FillBytes(make([]byte, size))),
	}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// TokenHash is the "ath" of an access token.
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))

	return b64(sum[:])
}

// Claims are the claims of a well-formed grant for the access token and the
// access point, valid from now for two minutes. A test changes or deletes
// members before it signs.
func (s *Signer) Claims(token, fileSystem, accessPointARN string, now time.Time) map[string]any {
	var jti [16]byte

	_, _ = rand.Read(jti[:])

	return map[string]any{
		"iss": s.Issuer,
		"aud": s.Audience,
		"iat": now.Unix(),
		"nbf": now.Unix(),
		"exp": now.Add(2 * time.Minute).Unix(),
		"jti": b64(jti[:]),
		"ath": TokenHash(token),
		"workspace": map[string]any{
			"type": "efs", "file_system_id": fileSystem, "access_point_arn": accessPointARN,
			"mount_path": "/workspace", "mode": "rw",
		},
	}
}

// Grant signs a well-formed grant.
func (s *Signer) Grant(tb testing.TB, token, fileSystem, accessPointARN string) string {
	tb.Helper()

	return s.Sign(tb, s.Claims(token, fileSystem, accessPointARN, time.Now()))
}

// Sign signs claims with the signer's key under the usual header.
func (s *Signer) Sign(tb testing.TB, claims map[string]any) string {
	tb.Helper()

	return SignWith(tb, s.key, map[string]any{"alg": "ES256", "kid": KeyID, "typ": "JWT"}, claims)
}

// SignWith signs claims with key under header, whatever the header says:
// the signature is always ES256 in the JWS form (R || S).
func SignWith(tb testing.TB, key *ecdsa.PrivateKey, header, claims map[string]any) string {
	tb.Helper()

	h, err := json.Marshal(header)
	if err != nil {
		tb.Fatal(err)
	}

	c, err := json.Marshal(claims)
	if err != nil {
		tb.Fatal(err)
	}

	signing := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(signing))

	r, sg, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		tb.Fatal(err)
	}

	size := (key.Curve.Params().BitSize + 7) / 8
	sig := append(r.FillBytes(make([]byte, size)), sg.FillBytes(make([]byte, size))...)

	return signing + "." + b64(sig)
}

// Key is the signer's private key, for a test that signs under another
// header.
func (s *Signer) Key() *ecdsa.PrivateKey { return s.key }
