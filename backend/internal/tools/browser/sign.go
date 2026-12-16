package browser

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// How the two streams of a browser session are authenticated, ported from
// the AgentCore Python SDK (reference/sources/aws-sdk-and-tools/
// bedrock-agentcore-sdk-python_browser_client.py):
//
//   - automation stream: a WebSocket upgrade of
//     <data plane>/browser-streams/{browser}/sessions/{session}/automation
//     signed with SigV4 request headers (generate_ws_headers);
//   - Live View stream: a SigV4 presigned URL of .../live-view, valid for at
//     most 300 seconds (generate_live_view_url).
//
// Both sign the GET of the https URL with the service name below and an
// empty body.
const (
	signingName = "bedrock-agentcore"
	// emptyPayloadHash is the SHA-256 of an empty body.
	emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// streamBase is the https base of the data plane: aws.endpoint when it is
// set (tests), otherwise the regional endpoint the SDK uses.
func (s *Service) streamBase() string {
	if e := s.cfg.AWS.Endpoint; e != "" {
		return strings.TrimRight(e, "/")
	}

	return "https://bedrock-agentcore." + s.aws.Region() + ".amazonaws.com"
}

func (s *Service) streamURL(browserIdentifier, sessionID, stream string) string {
	return s.streamBase() + "/browser-streams/" + url.PathEscape(browserIdentifier) +
		"/sessions/" + url.PathEscape(sessionID) + "/" + stream
}

// signAutomation returns the WebSocket address of an automation stream and
// the SigV4 headers of its upgrade request: Authorization, X-Amz-Date and,
// for temporary credentials, X-Amz-Security-Token. They are sent by agentbox
// itself and never handed to a caller.
func signAutomation(
	ctx context.Context, creds aws.Credentials, region, httpsURL string, now time.Time,
) (wsURL string, headers http.Header, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpsURL, http.NoBody)
	if err != nil {
		return "", nil, fmt.Errorf("automation stream address: %w", err)
	}

	err = v4.NewSigner().SignHTTP(ctx, creds, req, emptyPayloadHash, signingName, region, now)
	if err != nil {
		return "", nil, fmt.Errorf("sign automation stream: %w", err)
	}

	headers = http.Header{}

	for _, name := range []string{"Authorization", "X-Amz-Date", "X-Amz-Security-Token"} {
		if v := req.Header.Get(name); v != "" {
			headers.Set(name, v)
		}
	}

	return toWebSocketScheme(httpsURL), headers, nil
}

// presignLiveView returns a presigned Live View address valid for ttl.
func presignLiveView(
	ctx context.Context, creds aws.Credentials, region, httpsURL string, ttl time.Duration, now time.Time,
) (string, error) {
	seconds := int(ttl / time.Second)
	if seconds < 1 || ttl > liveViewMaxTTL {
		return "", fmt.Errorf("live view lifetime %s is outside 1s..%s", ttl, liveViewMaxTTL)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpsURL, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("live view address: %w", err)
	}

	q := req.URL.Query()
	q.Set("X-Amz-Expires", strconv.Itoa(seconds))
	req.URL.RawQuery = q.Encode()

	signed, _, err := v4.NewSigner().PresignHTTP(ctx, creds, req, emptyPayloadHash, signingName, region, now)
	if err != nil {
		return "", fmt.Errorf("presign live view: %w", err)
	}

	return signed, nil
}

func toWebSocketScheme(u string) string {
	switch {
	case strings.HasPrefix(u, "https://"):
		return "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		return "ws://" + strings.TrimPrefix(u, "http://")
	}

	return u
}
