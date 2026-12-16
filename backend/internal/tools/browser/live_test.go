package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol"
	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/core"
)

// The live tests of this package call AgentCore Browser directly, below the
// service, with the process's own AWS credentials. They pin down what the
// service relies on (docs/architecture.zh.md §12 items 6, 7, 18 and 21): how
// the two streams are signed, what AWS does with a second automation stream
// and with a paused one, and how profiles and repeated calls behave. The
// service itself is driven end to end by internal/app/live_browser_test.go.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -count=1 -run TestLive -v ./internal/tools/browser/
//
// Nothing here logs a presigned address or a credential.

const liveBrowser = "aws.browser.v1"

type liveEnv struct {
	cfg    aws.Config
	region string
	client *sdkClient
	creds  aws.Credentials
}

func newLiveEnv(t *testing.T) *liveEnv {
	t.Helper()

	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to call the real AgentCore Browser API")
	}

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}

	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}

	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	client, ok := sdkFactory("")(cfg).(*sdkClient)
	if !ok {
		t.Fatal("sdkFactory did not return the SDK client")
	}

	return &liveEnv{cfg: cfg, region: region, client: client, creds: creds}
}

// start starts a session that is stopped when the test ends.
func (e *liveEnv) start(t *testing.T, in StartSessionInput) string {
	t.Helper()

	in.BrowserIdentifier = liveBrowser
	if in.ClientToken == "" {
		in.ClientToken = newClientToken()
	}

	if in.Name == "" {
		in.Name = "agentbox-live-" + core.NewID()
	}

	if in.TimeoutSeconds == 0 {
		in.TimeoutSeconds = 600
	}

	if in.ViewportWidth == 0 {
		in.ViewportWidth, in.ViewportHeight = defaultViewportWidth, defaultViewportHeight
	}

	out, err := e.client.StartSession(context.Background(), in)
	if err != nil {
		t.Fatalf("StartBrowserSession: %v", err)
	}

	t.Logf("StartBrowserSession: request id %s", out.RequestID)

	t.Cleanup(func() {
		_, err := e.client.StopSession(context.Background(), liveBrowser, out.SessionID, newClientToken())
		if err != nil && kindOf(err) != ErrorNotFound {
			t.Errorf("cleanup: StopBrowserSession: %v", err)
		}
	})

	return out.SessionID
}

func (e *liveEnv) streamURL(sessionID, stream string) string {
	return "https://bedrock-agentcore." + e.region + ".amazonaws.com/browser-streams/" + liveBrowser +
		"/sessions/" + sessionID + "/" + stream
}

// dial opens the automation stream the way the proxy does.
func (e *liveEnv) dial(ctx context.Context, sessionID string) (*websocket.Conn, int, error) {
	wsURL, headers, err := signAutomation(ctx, e.creds, e.region, e.streamURL(sessionID, "automation"), time.Now())
	if err != nil {
		return nil, 0, err
	}

	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: headers})

	status := 0
	if resp != nil {
		status = resp.StatusCode
	}

	if err != nil {
		// The library's error text can repeat the address; keep the status.
		return nil, status, errors.New("automation stream upgrade failed")
	}

	conn.SetReadLimit(defaultMessageLimit)

	return conn, status, nil
}

// cdpCall sends one browser-level CDP command and waits for its answer.
func cdpCall(ctx context.Context, conn *websocket.Conn, id int, method string) (json.RawMessage, error) {
	msg := fmt.Sprintf(`{"id":%d,"method":%q}`, id, method)

	err := conn.Write(ctx, websocket.MessageText, []byte(msg))
	if err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("read: %w", err)
		}

		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}

		if json.Unmarshal(data, &reply) != nil || reply.ID != id {
			continue
		}

		if len(reply.Error) > 0 {
			return nil, fmt.Errorf("cdp error: %s", reply.Error)
		}

		return reply.Result, nil
	}
}

func closeStatus(err error) string {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		return fmt.Sprintf("close %d %q", ce.Code, ce.Reason)
	}

	if err == nil {
		return "open"
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "open (no frame before the deadline)"
	}

	return "dropped without a close frame"
}

// TestLiveSessionCalls measures the session calls the lifecycle relies on.
func TestLiveSessionCalls(t *testing.T) { //nolint:paralleltest // real AWS sessions; keep them few and sequential
	e := newLiveEnv(t)
	ctx := context.Background()

	in := StartSessionInput{
		ClientToken: newClientToken(), Name: "agentbox-live-" + core.NewID(),
		TimeoutSeconds: 420, ViewportWidth: 1280, ViewportHeight: 720,
	}
	id := e.start(t, in)

	// The same client token and parameters: the same session.
	in.BrowserIdentifier = liveBrowser

	again, err := e.client.StartSession(ctx, in)
	if err != nil || again.SessionID != id {
		t.Errorf("a repeat with the same client token must return the same session: %v, same=%v",
			err, again.SessionID == id)
	}

	// The same client token with other parameters: a conflict, no session.
	other := in
	other.TimeoutSeconds = 480

	_, err = e.client.StartSession(ctx, other)
	if kindOf(err) != ErrorConflict {
		t.Errorf("the same client token with other parameters: want a conflict, got %v", err)
	}

	got, err := e.client.data.GetBrowserSession(ctx, &bedrockagentcore.GetBrowserSessionInput{
		BrowserIdentifier: aws.String(liveBrowser), SessionId: aws.String(id),
	})
	if err != nil {
		t.Fatalf("GetBrowserSession: %v", err)
	}

	if aws.ToInt32(got.SessionTimeoutSeconds) != 420 || got.ViewPort == nil ||
		aws.ToInt32(got.ViewPort.Width) != 1280 || aws.ToInt32(got.ViewPort.Height) != 720 ||
		got.Status != types.BrowserSessionStatusReady || aws.ToString(got.Name) != in.Name {
		t.Errorf("GetBrowserSession: timeout %d, viewport %+v, status %s",
			aws.ToInt32(got.SessionTimeoutSeconds), got.ViewPort, got.Status)
	}

	// The stream addresses AWS returns are the ones streamURL builds.
	if got.Streams == nil || got.Streams.AutomationStream == nil || got.Streams.LiveViewStream == nil {
		t.Fatalf("GetBrowserSession returned no streams")
	}

	if a := aws.ToString(got.Streams.AutomationStream.StreamEndpoint); a != toWebSocketScheme(e.streamURL(id, "automation")) {
		t.Errorf("automation stream endpoint is not the address agentbox builds: %s", a)
	}

	if l := aws.ToString(got.Streams.LiveViewStream.StreamEndpoint); l != e.streamURL(id, "live-view") {
		t.Errorf("live view stream endpoint is not the address agentbox builds: %s", l)
	}

	t.Logf("streams: automation %s, live view present",
		got.Streams.AutomationStream.StreamStatus)

	// A session is found by its name at once.
	found, ok, err := e.client.FindSession(ctx, liveBrowser, in.Name)
	if err != nil || !ok || found != id {
		t.Errorf("FindSession right after the start: found=%v err=%v", ok, err)
	}

	// Stop, then stop again with the same token and with a new one: the
	// service must be able to treat both repeats as "already gone".
	stopToken := newClientToken()

	_, err = e.client.StopSession(ctx, liveBrowser, id, stopToken)
	if err != nil {
		t.Fatalf("StopBrowserSession: %v", err)
	}

	_, err = e.client.StopSession(ctx, liveBrowser, id, stopToken)
	t.Logf("a second stop with the same client token: kind %d, %v", kindOf(err), err)

	if err != nil && kindOf(err) != ErrorNotFound {
		t.Errorf("a repeated stop must succeed or be ErrorNotFound, got kind %d: %v", kindOf(err), err)
	}

	_, err = e.client.StopSession(ctx, liveBrowser, id, newClientToken())
	t.Logf("a second stop with a new client token: kind %d, %v", kindOf(err), err)

	if err != nil && kindOf(err) != ErrorNotFound {
		t.Errorf("a stop of a terminated session must succeed or be ErrorNotFound, got kind %d: %v", kindOf(err), err)
	}

	_, err = e.client.StopSession(ctx, liveBrowser, "01ZZZZZZZZZZZZZZZZZZZZZZZZ", newClientToken())
	if kindOf(err) != ErrorNotFound {
		t.Errorf("a stop of an unknown session: want ErrorNotFound, got kind %d: %v", kindOf(err), err)
	}

	// A terminated session is no longer found by name, and a repeat of its
	// start returns the terminated session without an error.
	_, ok, err = e.client.FindSession(ctx, liveBrowser, in.Name)
	if err != nil || ok {
		t.Errorf("FindSession after the stop: found=%v err=%v", ok, err)
	}

	late, err := e.client.StartSession(ctx, in)
	t.Logf("a repeat of the start after the stop: same id %v, err %v", late.SessionID == id, err)
}

// TestLiveStreams measures the automation stream and Live View: the SigV4
// upgrade, a second stream, a paused stream, and the presigned address.
func TestLiveStreams(t *testing.T) { //nolint:paralleltest // real AWS sessions; keep them few and sequential
	e := newLiveEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)

	defer cancel()

	id := e.start(t, StartSessionInput{})

	first, status, err := e.dial(ctx, id)
	if err != nil {
		t.Fatalf("automation stream upgrade: http status %d", status)
	}

	defer func() { _ = first.CloseNow() }()

	version, err := cdpCall(ctx, first, 1, "Browser.getVersion")
	if err != nil {
		t.Fatalf("Browser.getVersion: %v", err)
	}

	var v struct {
		Product         string `json:"product"`
		ProtocolVersion string `json:"protocolVersion"`
	}

	_ = json.Unmarshal(version, &v)
	t.Logf("automation stream: http status %d, %s, CDP %s", status, v.Product, v.ProtocolVersion)

	// A second automation stream while the first is connected.
	second, status2, err := e.dial(ctx, id)
	if err != nil {
		t.Logf("a second automation stream is refused: http status %d", status2)
	} else {
		_, err2 := cdpCall(ctx, second, 1, "Browser.getVersion")
		_, err1 := cdpCall(ctx, first, 2, "Browser.getVersion")
		t.Logf("a second automation stream is accepted (http %d): second usable=%v, first still usable=%v (%s)",
			status2, err2 == nil, err1 == nil, closeStatus(err1))

		_ = second.Close(websocket.StatusNormalClosure, "")

		if err1 != nil {
			_ = first.CloseNow()

			first, _, err = e.dial(ctx, id)
			if err != nil {
				t.Fatal("automation stream upgrade after the second stream closed failed")
			}
		}
	}

	// Pause the automation stream (human takeover).
	reqID, err := e.client.SetAutomation(ctx, liveBrowser, id, false)
	if err != nil {
		t.Fatalf("UpdateBrowserStream DISABLED: %v", err)
	}

	rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
	_, err = cdpCall(rctx, first, 3, "Browser.getVersion")

	rcancel()
	t.Logf("UpdateBrowserStream DISABLED (request id %s): the connected stream is %s", reqID, closeStatus(err))

	if err == nil {
		t.Errorf("a paused automation stream still answers CDP commands on a connected stream")
	}

	paused, pausedStatus, err := e.dial(ctx, id)
	if err == nil {
		pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
		_, perr := cdpCall(pctx, paused, 1, "Browser.getVersion")

		pcancel()
		t.Errorf("a new stream is accepted while paused (http %d): usable=%v (%s)",
			pausedStatus, perr == nil, closeStatus(perr))

		_ = paused.CloseNow()
	} else {
		t.Logf("a new automation stream while paused is refused: http status %d", pausedStatus)
	}

	got, err := e.client.data.GetBrowserSession(ctx, &bedrockagentcore.GetBrowserSessionInput{
		BrowserIdentifier: aws.String(liveBrowser), SessionId: aws.String(id),
	})
	if err != nil || got.Streams == nil || got.Streams.AutomationStream == nil ||
		got.Streams.AutomationStream.StreamStatus != types.AutomationStreamStatusDisabled {
		t.Errorf("GetBrowserSession while paused: %v", err)
	}

	// Pausing twice and resuming twice are both accepted.
	_, err = e.client.SetAutomation(ctx, liveBrowser, id, false)
	if err != nil {
		t.Errorf("UpdateBrowserStream DISABLED twice: %v", err)
	}

	reqID, err = e.client.SetAutomation(ctx, liveBrowser, id, true)
	if err != nil {
		t.Fatalf("UpdateBrowserStream ENABLED: %v", err)
	}

	_, err = e.client.SetAutomation(ctx, liveBrowser, id, true)
	if err != nil {
		t.Errorf("UpdateBrowserStream ENABLED twice: %v", err)
	}

	resumed, status, err := e.dial(ctx, id)
	if err != nil {
		t.Fatalf("automation stream upgrade after resume: http status %d", status)
	}

	defer func() { _ = resumed.CloseNow() }()

	_, err = cdpCall(ctx, resumed, 1, "Browser.getVersion")
	t.Logf("UpdateBrowserStream ENABLED (request id %s): a new stream works: %v", reqID, err == nil)

	if err != nil {
		t.Errorf("CDP after resume: %v", err)
	}

	e.liveView(ctx, t, id)
}

// liveView presigns the Live View address as the service does and asks AWS
// whether it accepts the signature.
func (e *liveEnv) liveView(ctx context.Context, t *testing.T, sessionID string) {
	t.Helper()

	signed, err := presignLiveView(ctx, e.creds, e.region, e.streamURL(sessionID, "live-view"), 60*time.Second, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal("the presigned address does not parse")
	}

	q := u.Query()
	if u.Scheme != "https" || !strings.HasSuffix(u.Path, "/live-view") || q.Get("X-Amz-Expires") != "60" ||
		q.Get("X-Amz-Signature") == "" || q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" ||
		!strings.Contains(q.Get("X-Amz-Credential"), "/"+e.region+"/"+signingName+"/aws4_request") {
		t.Errorf("presigned Live View address: unexpected shape (parameters %v)", paramNames(q))
	}

	// The same address with a broken signature, and with no signature.
	q.Set("X-Amz-Signature", strings.Repeat("0", 64))
	u.RawQuery = q.Encode()
	wrong := u.String()
	bare := e.streamURL(sessionID, "live-view")

	// A plain GET is not how the stream is used; it is recorded only.
	t.Logf("GET of the presigned Live View address: %s; with a wrong signature: %s; unsigned: %s",
		getStatus(ctx, t, signed), getStatus(ctx, t, wrong), getStatus(ctx, t, bare))

	// The DCV client opens WebSockets below the address (first .../auth),
	// carrying its query string and the subprotocol "dcv". AWS checks the
	// signature on each upgrade.
	good, bad, none := upgradeStatus(ctx, signed), upgradeStatus(ctx, wrong), upgradeStatus(ctx, bare)
	again := upgradeStatus(ctx, signed)
	t.Logf("WebSocket upgrade of <presigned>/auth: %d, a second time: %d; with a wrong signature: %d; unsigned: %d",
		good, again, bad, none)

	if good != http.StatusSwitchingProtocols {
		t.Errorf("AWS did not accept the presigned Live View address: http status %d", good)
	}

	if bad != http.StatusForbidden || none != http.StatusForbidden {
		t.Errorf("a Live View upgrade without a valid signature: want 403, got %d and %d", bad, none)
	}

	// An expired address is refused.
	short, err := presignLiveView(ctx, e.creds, e.region, e.streamURL(sessionID, "live-view"), time.Second, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(3 * time.Second)

	expired := upgradeStatus(ctx, short)
	t.Logf("WebSocket upgrade of an expired presigned address: %d", expired)

	if expired != http.StatusForbidden {
		t.Errorf("an expired Live View address: want 403, got %d", expired)
	}
}

// upgradeStatus tries the first WebSocket upgrade a DCV client makes with a
// Live View address and returns the HTTP status.
func upgradeStatus(ctx context.Context, address string) int {
	u, err := url.Parse(address)
	if err != nil {
		return 0
	}

	u.Scheme = "wss"
	u.Path += "/auth"

	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{Subprotocols: []string{"dcv"}})
	if err == nil {
		_ = conn.CloseNow()
	}

	if resp == nil {
		return 0
	}

	return resp.StatusCode
}

// getStatus fetches an address and returns the status and the error type AWS
// names, never the address.
func getStatus(ctx context.Context, t *testing.T, address string) string {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		t.Fatal("bad address")
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "transport error"
	}

	defer func() { _ = res.Body.Close() }()

	return fmt.Sprintf("%d %s %s", res.StatusCode, res.Header.Get("Content-Type"), res.Header.Get("X-Amzn-Errortype"))
}

func paramNames(q url.Values) []string {
	out := make([]string, 0, len(q))
	for k := range q {
		out = append(out, k)
	}

	return out
}

// TestLiveProfiles measures the control plane calls behind profiles: the
// name filter of ListBrowserProfiles, a duplicate name, and saving a session.
// It deletes the profile it creates.
func TestLiveProfiles(t *testing.T) { //nolint:paralleltest // real AWS sessions; keep them few and sequential
	e := newLiveEnv(t)
	ctx := context.Background()

	name := profileName("live-test-owner-"+core.NewID(), "p")

	_, found, err := e.client.FindProfile(ctx, name)
	if err != nil || found {
		t.Fatalf("ListBrowserProfiles for a new name: found=%v err=%v", found, err)
	}

	token := newClientToken()

	profileID, err := e.client.CreateProfile(ctx, name, token)
	if err != nil {
		t.Fatalf("CreateBrowserProfile: %v", err)
	}

	t.Cleanup(func() {
		_, err := e.client.control.DeleteBrowserProfile(ctx, &bedrockagentcorecontrol.DeleteBrowserProfileInput{
			ProfileId: aws.String(profileID),
		})
		if err != nil {
			t.Errorf("cleanup: DeleteBrowserProfile: %v", err)
		}
	})

	if !strings.HasPrefix(profileID, name+"-") {
		t.Logf("the profile identifier does not start with the name")
	}

	again, err := e.client.CreateProfile(ctx, name, token)
	t.Logf("CreateBrowserProfile again with the same client token: same id %v, kind %d", again == profileID, kindOf(err))

	_, err = e.client.CreateProfile(ctx, name, newClientToken())
	if kindOf(err) != ErrorConflict {
		t.Errorf("a second profile of the same name: want a conflict, got kind %d: %v", kindOf(err), err)
	}

	got, found, err := e.client.FindProfile(ctx, name)
	if err != nil || !found || got != profileID {
		t.Errorf("ListBrowserProfiles right after the creation: found=%v err=%v", found, err)
	}

	// Is the name filter exact, or a prefix?
	out, err := e.client.control.ListBrowserProfiles(ctx, &bedrockagentcorecontrol.ListBrowserProfilesInput{
		Name: aws.String(name[:20]),
	})
	if err != nil {
		t.Errorf("ListBrowserProfiles with a prefix: %v", err)
	} else {
		t.Logf("ListBrowserProfiles with a 20-character prefix of the name returned %d profiles", len(out.ProfileSummaries))
	}

	// Save a session into the profile, then start a session from it.
	id := e.start(t, StartSessionInput{})

	err = e.client.SaveProfile(ctx, liveBrowser, id, profileID, newClientToken())
	if err != nil {
		t.Fatalf("SaveBrowserSessionProfile: %v", err)
	}

	e.start(t, StartSessionInput{ProfileID: profileID})
}
