// Response headers and the request-origin check of the HTTP port.

package server

import (
	"net/http"
)

// BrowserGuard is the outermost HTTP middleware of the viewer's API.
//
// Every response:
//
//   - Cache-Control: no-store. One answer (ConfirmView) carries a Live View
//     address and others set session cookies; no answer of this API is worth
//     caching, so none may be, in the browser or on the way to it. grpcmux
//     sets a stricter value of its own on the answers it writes, which
//     includes no-store; this one covers every other answer.
//   - Referrer-Policy: no-referrer, as on the page itself.
//
// Every request that can change something (any method but GET, HEAD and
// OPTIONS): when the browser says where the request came from
// (Sec-Fetch-Site, sent by every current browser), it must be this origin.
// The session cookies are SameSite=Strict, which already keeps them off
// requests started by other sites; this also refuses requests from other
// origins of the same site (a sibling subdomain), which SameSite does not.
// The page and this API are therefore served from one origin. A client that
// is not a browser sends no such header and is not affected: it has no
// session cookie either.
func BrowserGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Cache-Control", "no-store")
		header.Set("Referrer-Policy", "no-referrer")

		if !safeMethod(r.Method) {
			if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
				header.Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"permission_denied","error_code":7,` +
					`"error_description":"this API is called from the view page only"}`))

				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}
