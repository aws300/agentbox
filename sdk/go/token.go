package agentbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// TokenProvider returns the access token to send with the next request. The client calls it
// once per request (and once per CDP connection), so a provider may refresh the token at any
// time. It must return a JWT access token issued for agentbox (its "aud" is agentbox's API
// identifier) by an authorization server the agentbox deployment trusts.
//
// The SDK never obtains tokens itself: it has no login, no client secret and no token cache on
// disk. How to obtain a token is described in the package README.
type TokenProvider func(ctx context.Context) (string, error)

// StaticToken returns a provider that always returns token. Use it for tests and short demos:
// access tokens are short-lived, so a long-running program should use CachedToken with a
// function that obtains a fresh token.
func StaticToken(token string) TokenProvider {
	return func(context.Context) (string, error) { return token, nil }
}

// DefaultTokenLeeway is how long before its expiry CachedToken stops using a token.
const DefaultTokenLeeway = time.Minute

// CachedToken wraps fetch, which obtains a new token and reports when it expires, so that the
// token is kept in memory and reused until leeway before its expiry. A leeway of zero means
// DefaultTokenLeeway. A zero expiry means the token is not cached. Concurrent callers share
// one fetch. The token is never written anywhere but this process's memory.
func CachedToken(fetch func(ctx context.Context) (token string, expiry time.Time, err error), leeway time.Duration) TokenProvider {
	if leeway <= 0 {
		leeway = DefaultTokenLeeway
	}

	var (
		mu     sync.Mutex
		token  string
		expiry time.Time
	)

	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()

		if token != "" && time.Until(expiry) > leeway {
			return token, nil
		}

		t, exp, err := fetch(ctx)
		if err != nil {
			return "", err
		}

		token, expiry = t, exp

		return t, nil
	}
}

var errBadToken = errors.New("agentbox: the token provider returned an empty or malformed token")

// bearer calls the provider and checks the token is safe to put in a header. The token itself
// never appears in an error.
func (c *Client) bearer(ctx context.Context) (string, error) {
	tok, err := c.tokens(ctx)
	if err != nil {
		return "", fmt.Errorf("agentbox: token provider: %w", err)
	}

	tok = strings.TrimSpace(tok)
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", errBadToken
	}

	return "Bearer " + tok, nil
}
