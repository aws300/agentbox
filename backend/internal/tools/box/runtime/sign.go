package runtime

import (
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const (
	// signingName is the SigV4 service name of session endpoint requests
	// (reference/sources/aws-agentcore-devguide/runtime-session-endpoints.md).
	signingName = "bedrock-agentcore"
	// emptyPayloadHash is the SHA-256 of an empty payload. A session
	// endpoint request without X-Amz-Content-Sha256 is signed with it even
	// when it has a body, so that bodies can be streamed.
	emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	// errorHeader marks an answer of the AgentCore proxy itself, as opposed
	// to one of the application in the session.
	errorHeader = "X-Amzn-Bedrock-AgentCore-Runtime-Error"
	// requestIDHeader is the AWS request id of an answer from the session
	// endpoint.
	requestIDHeader = "X-Amzn-Requestid"
)

// hopByHop are the headers of one connection, never forwarded.
var hopByHop = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// hopTransport authenticates every request to one session endpoint host for
// that hop, and removes whatever the caller sent to authenticate itself. It
// is the Transport of a box.PortTarget and of the daemon client.
//
// Per request it: refuses any host but its own; drops Authorization,
// agentbox's own cookies, the AWS signing and platform headers (x-amz-*,
// x-amzn-*) and the hop-by-hop headers, keeping only a WebSocket upgrade; then signs with
// SigV4 using the principal's AWS session, or sets a relay token minted for
// the runtime.
type hopTransport struct {
	base http.RoundTripper
	host string // the only host requests may go to

	// IAM runtime.
	creds  aws.CredentialsProvider
	region string
	signer *v4.Signer

	// JWT runtime, and the identity header.
	jwt          bool
	passIdentity bool
	relay        core.Relay
	principal    *core.Principal
	audience     string

	now func() time.Time

	mu      sync.Mutex
	token   string
	tokenTo time.Time
}

// newHopTransport returns the transport for the session endpoint host of s.
func (b *Backend) newHopTransport(s box.Session, host string) *hopTransport {
	return &hopTransport{
		base:         b.transport,
		host:         host,
		creds:        s.AWS.Credentials,
		region:       regionOf(s),
		signer:       v4.NewSigner(),
		jwt:          isJWT(s.Env),
		passIdentity: s.Env.Runtime.PassIdentity,
		relay:        b.relay,
		principal:    s.Principal,
		audience:     s.Env.Runtime.ARN,
		now:          b.now,
	}
}

// RoundTrip implements http.RoundTripper.
func (t *hopTransport) RoundTrip(in *http.Request) (*http.Response, error) {
	if in.URL.Host != t.host {
		return nil, fmt.Errorf("runtime: request to %q refused: the transport only reaches its box", in.URL.Host)
	}

	req := in.Clone(in.Context())
	req.Host = t.host
	sanitize(req.Header)

	if t.jwt || t.passIdentity {
		token, err := t.relayToken(req)
		if err != nil {
			return nil, err
		}

		if t.passIdentity {
			// Measured on 2026-12-16: the header reaches the daemon through
			// the session endpoint when the runtime's request header allow
			// list names it.
			req.Header.Set(IdentityHeader, token)
		}

		if t.jwt {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}

	if !t.jwt {
		if t.creds == nil {
			return nil, core.Internal(errors.New("runtime: no AWS credentials to sign the request with"))
		}

		creds, err := t.creds.Retrieve(req.Context())
		if err != nil {
			return nil, fmt.Errorf("runtime: AWS credentials: %w", err)
		}

		err = t.signer.SignHTTP(req.Context(), creds, req, emptyPayloadHash, signingName, t.region, t.now())
		if err != nil {
			return nil, fmt.Errorf("runtime: sign the request: %w", err)
		}
	}

	return t.base.RoundTrip(req) //nolint:wrapcheck // a transparent transport
}

// relayToken returns a relay token for the runtime, reusing one until
// shortly before it expires.
func (t *hopTransport) relayToken(req *http.Request) (string, error) {
	if t.relay == nil || t.principal == nil {
		return "", core.Internal(errors.New("runtime: a relay token is needed but no relay or no principal is available"))
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.token != "" && t.now().Add(30*time.Second).Before(t.tokenTo) {
		return t.token, nil
	}

	token, expires, err := t.relay.Token(req.Context(), t.principal, core.Hop{
		Audience: t.audience,
		Scopes:   []string{core.ScopeBoxUse},
	})
	if err != nil {
		return "", fmt.Errorf("runtime: relay token: %w", err)
	}

	t.token, t.tokenTo = token, expires

	return token, nil
}

// sanitize removes from h what must not travel to the session endpoint.
func sanitize(h http.Header) {
	upgrade := ""
	if headerHasToken(h, "Connection", "upgrade") {
		upgrade = h.Get("Upgrade")
	}

	// Headers a Connection header names are hop-by-hop too.
	for _, v := range h.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			if name = textproto.TrimString(name); name != "" {
				h.Del(name)
			}
		}
	}

	for _, name := range hopByHop {
		h.Del(name)
	}

	h.Del("Authorization")
	dropOwnCookies(h)

	for name := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") || strings.HasPrefix(lower, "x-amzn-") {
			h.Del(name)
		}
	}

	if upgrade != "" {
		h.Set("Connection", "Upgrade")
		h.Set("Upgrade", upgrade)
	}
}

// ownCookiePrefix is the prefix of the names of agentbox's own cookies (the
// session cookie of the sandbox domain). They authenticate a browser to
// agentbox and never reach a box; every other cookie belongs to the
// application in the box, which would not work without them.
const ownCookiePrefix = "__host-agentbox-"

func dropOwnCookies(h http.Header) {
	var kept []string

	for _, line := range h.Values("Cookie") {
		for part := range strings.SplitSeq(line, ";") {
			part = textproto.TrimString(part)

			name, _, _ := strings.Cut(part, "=")
			if part == "" || strings.HasPrefix(strings.ToLower(textproto.TrimString(name)), ownCookiePrefix) {
				continue
			}

			kept = append(kept, part)
		}
	}

	h.Del("Cookie")

	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(textproto.TrimString(part), token) {
				return true
			}
		}
	}

	return false
}

// portBase returns the address of a port inside the session: the first
// label of the session endpoint host prefixed with the port and two hyphens
// (reference/sources/aws-agentcore-devguide/runtime-session-endpoints.md,
// "Selecting the destination port and path"). The identifier in the host is
// the one AWS returned; it is not the runtime session id.
func (b *Backend) portBase(endpoint string, port int) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil, core.Internal(errors.New("runtime: the recorded session endpoint is not a URL"))
	}

	if u.Scheme != "https" && (u.Scheme != "http" || !b.allowHTTP) {
		return nil, core.Internal(errors.New("runtime: the session endpoint is not an https URL"))
	}

	return &url.URL{Scheme: u.Scheme, Host: strconv.Itoa(port) + "--" + u.Host}, nil
}
