package relay

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"

	"github.com/go-jose/go-jose/v4"
)

// publishedMaxAge is how long a verifier may cache the published documents.
const publishedMaxAge = "public, max-age=300"

// Paths returns the two request paths Handler serves: the discovery document
// and the key set. They are the path of the issuer URL followed by
// "/.well-known/openid-configuration" and "/jwks.json"; with the default
// issuer, /relay/.well-known/openid-configuration and /relay/jwks.json. Both
// are public and unauthenticated.
func (r *Relay) Paths() (discovery, jwks string) {
	base := ""

	u, err := url.Parse(r.issuer)
	if err == nil {
		base = u.EscapedPath()
	}

	return base + discoverySuffix, base + jwksSuffix
}

// Handler serves the discovery document and the public keys, GET and HEAD
// only. It is everything the relay exposes: there is no token endpoint, no
// registration and no login.
func (r *Relay) Handler() http.Handler {
	discoveryPath, jwksPath := r.Paths()

	// IAM (STS) and the AgentCore JWT authorizers of Gateway and Harness
	// accept a discovery document this small (architecture §12 items 1 and
	// 4, measured 2026-12-16). The endpoints an OpenID provider would list
	// (authorization, token, userinfo) do not exist here and are deliberately
	// absent.
	discovery := mustJSON(map[string]any{
		"issuer":                                r.issuer,
		"jwks_uri":                              r.issuer + jwksSuffix,
		"id_token_signing_alg_values_supported": r.algorithms(),
		"response_types_supported":              []string{"id_token"},
		"subject_types_supported":               []string{"pairwise"},
		"claims_supported":                      []string{"iss", "aud", "sub", "act", "scope", "iat", "exp", "jti"},
	})

	keys := mustJSON(jose.JSONWebKeySet{Keys: r.publishedKeys()})

	mux := http.NewServeMux()
	mux.Handle(discoveryPath, static(discovery, "application/json"))
	mux.Handle(jwksPath, static(keys, "application/jwk-set+json"))

	return mux
}

// publishedKeys are the keys of the JWKS: the signing key first, then the
// additional verification keys of a rotation (see the package comment).
func (r *Relay) publishedKeys() []jose.JSONWebKey {
	// Public() drops any private part, whatever the signer returned.
	jwk := r.signer.PublicJWK()
	keys := []jose.JSONWebKey{jwk.Public()}

	if more, ok := r.signer.(KeyPublisher); ok {
		for _, k := range more.AdditionalJWKs() {
			keys = append(keys, k.Public())
		}
	}

	return keys
}

// algorithms are the algorithms of the published keys, the signing key's
// first. A verifier that pins algorithms from the discovery document then
// already accepts the next key's when it becomes the signing key.
func (r *Relay) algorithms() []string {
	algs := []string{r.signer.Algorithm()}

	for _, k := range r.publishedKeys() {
		if k.Algorithm != "" && !slices.Contains(algs, k.Algorithm) {
			algs = append(algs, k.Algorithm)
		}
	}

	return algs
}

func static(body []byte, contentType string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

			return
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", publishedMaxAge)
		w.Header().Set("X-Content-Type-Options", "nosniff")

		if req.Method == http.MethodHead {
			return
		}

		_, _ = w.Write(body)
	})
}

// mustJSON encodes a value built from fixed types; it cannot fail.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("relay: encode published document: " + err.Error())
	}

	return b
}
