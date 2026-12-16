// Package agentbox is a thin client for agentbox: isolated boxes that run code, cloud browsers,
// web search, managed agents and toolsets, built on Amazon Bedrock AgentCore.
//
// The client does two things: it asks a TokenProvider for an access token, and it calls the
// agentbox API with that token as "Authorization: Bearer". It has no login, stores nothing on
// disk, and no method takes a user, organisation or tenant: the caller is whoever the token
// says it is.
//
// Calls use the Connect protocol with JSON (POST /agentbox.v1.<Service>/<Method>); the
// server-streaming calls (ExecuteCode, ExecuteCommand, InvokeAgent) use Connect streaming.
// The package uses the standard library only.
package agentbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Version is the version of this SDK, sent in the User-Agent header.
const Version = "0.1.0"

const (
	maxErrorBody   = 64 << 10
	maxUnaryBody   = 64 << 20
	maxRetryAfter  = 30 * time.Second
	defaultBackoff = time.Second
)

// Client calls one agentbox deployment. It is safe for concurrent use.
type Client struct {
	base          string
	tokens        TokenProvider
	http          *http.Client
	userAgent     string
	createRetries int
	allowHTTP     bool
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the HTTP client. Its timeout, if any, also bounds streaming calls, so
// prefer contexts for deadlines.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.http = hc } }

// WithUserAgent prefixes the User-Agent header with an application name.
func WithUserAgent(ua string) Option {
	return func(c *Client) { c.userAgent = ua + " " + c.userAgent }
}

// WithCreateRetries sets how many times CreateBox and StartBrowser are retried when they carry
// a name and the server answers unavailable (the result of the creation is not known yet).
// A named creation is idempotent, so the retry returns the same box. Default 3; 0 disables.
// Nothing else is retried automatically, executions in particular.
func WithCreateRetries(n int) Option { return func(c *Client) { c.createRetries = max(n, 0) } }

// WithInsecureHTTP allows a plain http:// base URL on a host other than localhost. The token
// is then sent unencrypted; use it only on a network you trust.
func WithInsecureHTTP() Option { return func(c *Client) { c.allowHTTP = true } }

// New returns a client for the agentbox at baseURL, for example "https://agentbox.example.com".
// tokens is called for every request.
func New(baseURL string, tokens TokenProvider, opts ...Option) (*Client, error) {
	if tokens == nil {
		return nil, errors.New("agentbox: a token provider is required")
	}

	c := &Client{
		base:          strings.TrimRight(baseURL, "/"),
		tokens:        tokens,
		http:          http.DefaultClient,
		userAgent:     "agentbox-go/" + Version,
		createRetries: 3,
	}
	for _, o := range opts {
		o(c)
	}

	u, err := url.Parse(c.base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("agentbox: invalid base URL %q", baseURL)
	}

	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, errors.New("agentbox: the base URL must not have a query, a fragment or user info")
	}

	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && (c.allowHTTP || isLoopback(u.Hostname())):
	default:
		return nil, errors.New("agentbox: the base URL must use https (http is allowed for localhost only)")
	}

	return c, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// BaseURL returns the base URL of the deployment.
func (c *Client) BaseURL() string { return c.base }

func (c *Client) newRequest(ctx context.Context, service, method, contentType string, body []byte) (*http.Request, error) {
	auth, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.base+"/agentbox.v1."+service+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("agentbox: %w", err)
	}

	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("User-Agent", c.userAgent)

	return req, nil
}

// unary makes one Connect unary call with JSON bodies.
func (c *Client) unary(ctx context.Context, service, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("agentbox: encode request: %w", err)
	}

	req, err := c.newRequest(ctx, service, method, "application/json", body)
	if err != nil {
		return err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("agentbox: %s/%s: %w", service, method, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))

		return errorFromResponse(resp.StatusCode, resp.Header, b)
	}

	b, err := io.ReadAll(io.LimitReader(resp.Body, maxUnaryBody))
	if err != nil {
		return fmt.Errorf("agentbox: %s/%s: read response: %w", service, method, err)
	}

	if out == nil {
		return nil
	}

	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("agentbox: %s/%s: decode response: %w", service, method, err)
	}

	return nil
}

// stream opens a Connect server-streaming call. The caller reads the body with an
// envelopeReader and closes it.
func (c *Client) stream(ctx context.Context, service, method string, in any) (io.ReadCloser, error) {
	msg, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("agentbox: encode request: %w", err)
	}

	req, err := c.newRequest(ctx, service, method, "application/connect+json", envelope(0, msg))
	if err != nil {
		return nil, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agentbox: %s/%s: %w", service, method, err)
	}

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		resp.Body.Close()

		return nil, errorFromResponse(resp.StatusCode, resp.Header, b)
	}

	return resp.Body, nil
}

// retryCreate runs call, retrying a named creation answered with unavailable.
func (c *Client) retryCreate(ctx context.Context, named bool, call func() error) error {
	err := call()
	for attempt := 0; named && attempt < c.createRetries; attempt++ {
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeUnavailable {
			return err
		}

		wait := e.RetryAfter
		if wait <= 0 {
			wait = defaultBackoff << attempt
		}

		wait = min(wait, maxRetryAfter)

		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()

			return err
		case <-t.C:
		}

		err = call()
	}

	return err
}
