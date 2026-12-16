package app

import (
	"fmt"
	"net/http"
	"strings"
)

// defaultRESTBodyBytes is grpcmux's default for Apis.MaxRequestBodyBytes. It
// is not exported there, so it is repeated here; restBodyLimit only needs it
// when the configuration leaves the limit unset.
const defaultRESTBodyBytes int64 = 32 << 20

// restPrefix is the prefix of every REST route (the google.api.http
// annotations in protos/agentbox/v1).
const restPrefix = "/v1/"

// restBodyLimit answers 413 to a REST request whose body is larger than the
// limit, before grpcmux reads it.
//
// grpcmux enforces Apis.MaxRequestBodyBytes itself, but reports an oversized
// REST body as RESOURCE_EXHAUSTED, which its REST error mapping turns into
// 429. A client reads 429 as "slow down and send it again", which can never
// succeed for a body that is too large; 413 says what is wrong. The Connect
// and gRPC protocols define RESOURCE_EXHAUSTED for an oversized message, so
// only the REST routes are handled here.
//
// A request that declares its length is refused from Content-Length, unread.
// A chunked request cannot be judged up front: its body is capped with
// http.MaxBytesReader, so reading past the limit fails and grpcmux answers
// 400 (INVALID_ARGUMENT), which is still a client error and never 429.
func restBodyLimit(limit int64) func(http.Handler) http.Handler {
	if limit <= 0 {
		limit = defaultRESTBodyBytes
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, restPrefix) || r.Body == nil || r.Body == http.NoBody ||
				isWebSocketUpgrade(r) {
				next.ServeHTTP(w, r)

				return
			}

			if r.ContentLength > limit {
				w.Header().Set("Content-Type", "application/json")
				// The body is not read, so the connection cannot be reused.
				w.Header().Set("Connection", "close")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = fmt.Fprintf(w,
					`{"error":"invalid_argument","errorCode":3,"errorDescription":"request body larger than %d bytes"}`, limit)

				return
			}

			r.Body = http.MaxBytesReader(w, r.Body, limit)

			next.ServeHTTP(w, r)
		})
	}
}

// isWebSocketUpgrade reports whether r asks for a WebSocket: the proxies under
// /v1/ carry no request body and must keep their connection untouched.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}
