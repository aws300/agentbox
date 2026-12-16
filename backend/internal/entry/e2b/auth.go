package e2b

import (
	"net/http"
	"strings"
)

// HeaderAPIKey is the header the E2B SDK puts its API key in
// (reference/sources/e2b/spec/openapi.yml, securitySchemes.ApiKeyAuth;
// the SDKs write it as "X-API-KEY": js-sdk/api_index.ts, python-sdk/api__init__.py).
const HeaderAPIKey = "X-API-Key"

// BearerFromE2BHeaders lets a client that can only fill in the E2B API key
// present an agentbox access token there (docs/e2b-compat-evaluation.zh.md
// §7.2). It must run before the identity middleware, which reads
// "Authorization: Bearer" only.
//
// It does one thing: when a request has no Authorization header and its
// X-API-Key holds a value shaped like a compact JWS, it moves that value to
// "Authorization: Bearer". The identity middleware then verifies it as any
// other access token; nothing here trusts it. An E2B API key ("e2b_...") is
// never identity: it is dropped and the request arrives unauthenticated. The
// X-API-Key header is removed in every case, so no key or token travels
// further under that name.
//
// The SDKs send "Authorization" in place of the key when the caller sets it
// in the API headers (js-sdk/api_index.ts, python-sdk/api__init__.py); that
// is the preferred carrier and passes through untouched.
//
// Verified on 2026-12-16 with the official Python and JavaScript SDKs
// (e2b 2.68.0), E2B_DOMAIN set and the JWT as E2B_API_KEY
// (internal/app, TestE2BSDK; architecture §12 item 17).
//
// UNVERIFIED (architecture §12 item 17): the JWT in the SDK's API headers
// ("Authorization") instead of the API key, and the agent frameworks that
// embed the SDK.
func BearerFromE2BHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys := r.Header.Values(HeaderAPIKey)
		if len(keys) == 0 {
			next.ServeHTTP(w, r)

			return
		}

		r = r.Clone(r.Context())
		r.Header.Del(HeaderAPIKey)

		if len(keys) == 1 && len(r.Header.Values("Authorization")) == 0 && looksLikeJWS(keys[0]) {
			r.Header.Set("Authorization", "Bearer "+keys[0])
		}

		next.ServeHTTP(w, r)
	})
}

// looksLikeJWS reports whether v has the shape of a compact JWS: three
// non-empty base64url segments. It is a routing test, not a verification.
func looksLikeJWS(v string) bool {
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return false
	}

	for _, p := range parts {
		if p == "" {
			return false
		}

		for _, c := range p {
			isB64 := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
			if !isB64 {
				return false
			}
		}
	}

	return true
}
