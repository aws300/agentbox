// What the handlers need to know about the HTTP request behind a Connect or
// gRPC-Web call.

package server

import (
	"context"
	"os"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
)

const headerSetCookie = "Set-Cookie"

// requestIsHTTPS tells whether the client connection was TLS, with the same
// rules as isHTTPS in the cookie middleware: TLS on this server, or a
// TLS-terminating proxy saying so. Defaults to true (deployments sit behind a
// TLS terminator); DEV_INSECURE_COOKIES=1 opts out for local development.
func requestIsHTTPS(ctx context.Context, call *connect.CallInfo) bool {
	if info, ok := connecthttp.ServerInfoForContext(ctx); ok && info.TLS() != nil {
		return true
	}

	header := call.RequestHeader()

	if strings.EqualFold(header.Get("X-Forwarded-Proto"), "https") {
		return true
	}

	if strings.EqualFold(header.Get("X-Forwarded-Scheme"), "https") {
		return true
	}

	if strings.Contains(strings.ToLower(header.Get("Forwarded")), "proto=https") {
		return true
	}

	return os.Getenv("DEV_INSECURE_COOKIES") != "1"
}
