package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// localEndpoint is the session endpoint every box has with WithLocalDaemon.
const localEndpoint = "http://local.boxd.invalid"

// WithLocalDaemon is for development and tests of the boxd mode without AWS:
// no AgentCore call is made, and every box of a boxd environment is the one
// daemon (images/base) that serves its box protocol at boxURL and its
// container contract at contractURL, for example
//
//	(cd images/base && go run ./cmd/boxd -root /tmp/ws -box-addr 127.0.0.1:8000 -contract-addr 127.0.0.1:8080)
//
// Creating a box initialises that daemon for the box's session, as
// InvokeAgentRuntime does in a real session, so of several boxes only the
// newest one works: the older ones are reported as ended, exactly like a box
// whose session AgentCore replaced. Stopping a box stops nothing. Requests to
// the daemon are still signed with the principal's AWS session, which the
// daemon ignores. The option is not reachable from configuration.
func WithLocalDaemon(boxURL, contractURL string) Option {
	return func(b *Backend) {
		target, err := url.Parse(boxURL)
		if err != nil || target.Host == "" {
			panic("runtime.WithLocalDaemon: boxURL is not a URL")
		}

		next := b.transport
		if next == nil {
			next = http.DefaultTransport
		}

		b.allowHTTP = true
		b.transport = localTransport{next: next, scheme: target.Scheme, host: target.Host}
		b.agentCore = func(context.Context, box.Session, *Backend) (agentCore, error) {
			return localAgentCore{contract: contractURL, client: &http.Client{Transport: next, Timeout: 30 * time.Second}}, nil
		}
	}
}

// localTransport delivers every session endpoint request to the local daemon.
type localTransport struct {
	next         http.RoundTripper
	scheme, host string
}

func (t localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = t.scheme, t.host

	return t.next.RoundTrip(out) //nolint:wrapcheck // a transparent transport
}

// localAgentCore stands in for AgentCore in front of the local daemon.
type localAgentCore struct {
	contract string
	client   *http.Client
}

func (l localAgentCore) invoke(ctx context.Context, _ target, payload []byte) (string, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.contract+"/invocations", bytes.NewReader(payload))
	if err != nil {
		return "", nil, fmt.Errorf("runtime: local daemon: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := l.client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("runtime: local daemon: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	answer, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("runtime: local daemon: initialisation answered %d", resp.StatusCode)
	}

	return localEndpoint, answer, nil
}

func (localAgentCore) command(
	context.Context, target, string, time.Duration, func(stdout, stderr string),
) (int, bool, error) {
	return 0, false, errors.New("runtime: the local daemon serves the boxd mode only")
}

func (localAgentCore) stop(context.Context, target, string) error { return nil }
