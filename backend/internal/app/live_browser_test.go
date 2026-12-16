package app_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol"
	"github.com/coder/websocket"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/config"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

// TestLiveBrowser drives the browser capability through the real server
// against real AgentCore Browser sessions (ambient AWS credentials,
// AWS_REGION, default us-west-2): the lifecycle, the CDP proxy with a bearer
// token and with a one-time ticket, Live View with human takeover, and
// profiles. It starts four short browser sessions and one profile, removes
// them, and checks that none is left.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -count=1 -timeout 15m -run TestLiveBrowser -v ./internal/app/
//
// AGENTBOX_LIVE_SOAK sets how long one CDP connection is kept in use
// (default 130s, longer than four lease lifetimes).
//
// Nothing here logs a token, a ticket or a presigned address.

const browserPolicy = `
permit (principal,
        action in [Action::"browser:start", Action::"browser:stop", Action::"browser:profile",
                   Action::"browser:automate", Action::"browser:view", Action::"browser:control"],
        resource == Environment::"browser");
`

const (
	liveBrowserID     = "aws.browser.v1"
	browserScopes     = "browser:use browser:cdp browser:view"
	viewPageURL       = "https://view.example.test"
	liveViewTTL       = 60 * time.Second
	browserSessionTTL = 15 * time.Minute
	cookieProbe       = "agentbox_probe=kept"
)

// startBrowserServer runs the server with one browser environment, a quota
// of two browsers and the internal listener.
func startBrowserServer(t *testing.T, is *issuer, certs *pki) (string, string, string) {
	t.Helper()

	internalAddr := freeAddr(t)
	httpAddr := freeAddr(t)
	base := "http://" + strings.Replace(httpAddr, "127.0.0.1", "localhost", 1)

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}

	ab, err := config.Parse(fmt.Appendf(nil, `
server:
  public_url: %q
  view_page_url: %q
  internal:
    addr: %q
    cert_file: %q
    key_file: %q
    client_ca_file: %q
    allowed_client_names: [viewer]
issuers:
  - name: local
    issuer: %q
    discovery: %q
    algorithms: [ES256]
    max_token_ttl: 1h
    access_token: {typ: [at+jwt], absent: [at_hash, cnf.jkt]}
    partition: [project_id]
    owner: {subject: sub, actor: act.sub}
    principal_kinds:
      user: {absent: [act]}
      delegated: {equals: {act.kind: agent}, required: [act.sub]}
    aws_tags: {Project: project_id}
policy: {inline: %q}
relay: {dev_key: true, algorithm: RS256}
aws: {region: %q, credential_mode: ambient}
environments:
  - name: browser
    backend: browser
    version: "1"
    max_session_ttl: %s
    browser: {live_view_ttl: %s}
quotas: {max_browsers: 2}
`, base, viewPageURL, internalAddr, certs.path("server.crt"), certs.path("server.key"), certs.path("ca.crt"),
		is.URL, is.URL+"/.well-known/openid-configuration", browserPolicy, region, browserSessionTTL, liveViewTTL))
	if err != nil {
		t.Fatal(err)
	}

	cfg := app.DefaultConfig()

	gs, err := app.New(context.Background(), &cfg, ab,
		grpcmux.WithHTTPAddr(httpAddr), grpcmux.WithGrpcAddr(freeAddr(t)), grpcmux.WithMetricsAddr(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = gs.Run() }()

	for range 100 {
		res, err := http.Get(base + "/healthz") //nolint:noctx // a probe in a test
		if err == nil {
			_ = res.Body.Close()

			if res.StatusCode == http.StatusOK {
				return base, internalAddr, region
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal("the server did not become healthy")

	return "", "", ""
}

// liveBrowsers is the state of one run.
type liveBrowsers struct {
	is           *issuer
	certs        *pki
	base         string
	internalAddr string

	data    *bedrockagentcore.Client
	control *bedrockagentcorecontrol.Client
	// since is when the run began: sessions and profiles created after it
	// with agentbox's name prefixes are this run's.
	since time.Time
}

// alice is the agent acting for alice; bob another agent's user.
func (l *liveBrowsers) alice(t *testing.T) string {
	t.Helper()

	return l.is.token(t, l.base, "alice", browserScopes)
}

func (l *liveBrowsers) bob(t *testing.T) string {
	t.Helper()

	return l.is.token(t, l.base, "bob", browserScopes)
}

type browserView struct {
	BrowserID  string    `json:"browserId"`
	Name       string    `json:"name"`
	State      string    `json:"state"`
	Control    string    `json:"control"`
	ExpireTime time.Time `json:"expireTime"`
}

func decodeBrowser(t *testing.T, r reply) browserView {
	t.Helper()

	var out struct {
		Browser browserView `json:"browser"`
	}

	err := json.Unmarshal(r.body, &out)
	if err != nil || out.Browser.BrowserID == "" {
		t.Fatalf("not a browser: status %d: %s", r.status, r.body)
	}

	return out.Browser
}

// startBrowser starts a browser as alice and stops it when the test ends.
func (l *liveBrowsers) startBrowser(t *testing.T, body string) browserView {
	t.Helper()

	r := call(t, http.MethodPost, l.base+"/v1/browsers", l.alice(t), body)
	if r.status != http.StatusOK {
		t.Fatalf("start browser %s: status %d: %s", body, r.status, r.body)
	}

	b := decodeBrowser(t, r)

	t.Cleanup(func() {
		r := call(t, http.MethodPost, l.base+"/v1/browsers/"+b.BrowserID+":stop", l.alice(t), "{}")
		if r.status != http.StatusOK || decodeBrowser(t, r).State != "BROWSER_STATE_STOPPED" {
			t.Errorf("cleanup: stop browser: status %d: %s", r.status, r.body)
		}
	})

	return b
}

// sessions returns this run's AgentCore sessions that are still running.
func (l *liveBrowsers) sessions(t *testing.T) []types.BrowserSessionSummary {
	t.Helper()

	out, err := l.data.ListBrowserSessions(context.Background(), &bedrockagentcore.ListBrowserSessionsInput{
		BrowserIdentifier: aws.String(liveBrowserID),
		Status:            types.BrowserSessionStatusReady,
		MaxResults:        aws.Int32(100),
	})
	if err != nil {
		t.Fatalf("ListBrowserSessions: %v", err)
	}

	var mine []types.BrowserSessionSummary

	for _, s := range out.Items {
		if strings.HasPrefix(aws.ToString(s.Name), "agentbox-") && s.CreatedAt != nil && !s.CreatedAt.Before(l.since) {
			mine = append(mine, s)
		}
	}

	return mine
}

// cdp is a minimal CDP client over one WebSocket: one command at a time.
type cdp struct {
	conn *websocket.Conn
	next int
}

// dialCDP opens the CDP proxy. token is sent as a bearer header when it is
// not empty. It returns the HTTP status of a refused upgrade.
func dialCDP(ctx context.Context, address, token string, header http.Header) (*cdp, int, error) {
	if header == nil {
		header = http.Header{}
	}

	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}

	conn, resp, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPHeader: header})

	status := 0
	if resp != nil {
		status = resp.StatusCode
	}

	if err != nil {
		// The library's error text can repeat the address, and the address
		// can hold a ticket.
		return nil, status, errors.New("CDP upgrade refused")
	}

	conn.SetReadLimit(64 << 20)

	return &cdp{conn: conn}, status, nil
}

func (c *cdp) close() { _ = c.conn.Close(websocket.StatusNormalClosure, "") }

// send runs one command, on the page session when sessionID is not empty,
// and decodes its result into out.
func (c *cdp) send(ctx context.Context, sessionID, method string, params, out any) error {
	c.next++

	msg := map[string]any{"id": c.next, "method": method}
	if params != nil {
		msg["params"] = params
	}

	if sessionID != "" {
		msg["sessionId"] = sessionID
	}

	raw, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}

	err = c.conn.Write(ctx, websocket.MessageText, raw)
	if err != nil {
		return fmt.Errorf("%s: write: %w", method, err)
	}

	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("%s: read: %w", method, err)
		}

		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}

		if json.Unmarshal(data, &reply) != nil || reply.ID != c.next {
			continue // an event, or the answer to an abandoned command
		}

		if reply.Error != nil {
			return fmt.Errorf("%s: %s", method, reply.Error.Message)
		}

		if out == nil {
			return nil
		}

		return json.Unmarshal(reply.Result, out)
	}
}

// page attaches to the browser's first page and returns its CDP session.
func (c *cdp) page(ctx context.Context) (string, error) {
	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}

	err := c.send(ctx, "", "Target.getTargets", nil, &targets)
	if err != nil {
		return "", err
	}

	targetID := ""

	for _, target := range targets.TargetInfos {
		if target.Type == "page" {
			targetID = target.TargetID

			break
		}
	}

	if targetID == "" {
		var created struct {
			TargetID string `json:"targetId"`
		}

		err = c.send(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &created)
		if err != nil {
			return "", err
		}

		targetID = created.TargetID
	}

	var attached struct {
		SessionID string `json:"sessionId"`
	}

	err = c.send(ctx, "", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}, &attached)
	if err != nil {
		return "", err
	}

	return attached.SessionID, c.send(ctx, attached.SessionID, "Page.enable", nil, nil)
}

// eval evaluates a JavaScript expression on the page and returns its value
// as a string.
func (c *cdp) eval(ctx context.Context, session, expression string) (string, error) {
	var out struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}

	err := c.send(ctx, session, "Runtime.evaluate",
		map[string]any{"expression": expression, "returnByValue": true}, &out)
	if err != nil {
		return "", err
	}

	if out.ExceptionDetails != nil {
		return "", fmt.Errorf("evaluate: %s", out.ExceptionDetails.Text)
	}

	return fmt.Sprint(out.Result.Value), nil
}

// open navigates the page and waits until it has loaded.
func (c *cdp) open(ctx context.Context, session, address string) error {
	err := c.send(ctx, session, "Page.navigate", map[string]any{"url": address}, nil)
	if err != nil {
		return err
	}

	for range 100 {
		state, err := c.eval(ctx, session, "document.readyState + ' ' + location.href")
		if err == nil && state == "complete "+address {
			return nil
		}

		time.Sleep(200 * time.Millisecond)
	}

	return fmt.Errorf("%s did not load", address)
}

func TestLiveBrowser(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to start real AgentCore Browser sessions")
	}

	l := &liveBrowsers{is: newIssuer(t), certs: newPKI(t), since: time.Now().Add(-5 * time.Second)}

	var region string

	l.base, l.internalAddr, region = startBrowserServer(t, l.is, l.certs)

	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}

	l.data = bedrockagentcore.NewFromConfig(awsCfg)
	l.control = bedrockagentcorecontrol.NewFromConfig(awsCfg)

	// Registered first, so it runs last: after every browser was stopped
	// through the API, nothing of this run may be left at AWS.
	t.Cleanup(func() { l.sweep(t) })

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	name := fmt.Sprintf("live-%d", time.Now().Unix())
	main := l.startBrowser(t, fmt.Sprintf(`{"name":%q}`, name))
	browserURL := l.base + "/v1/browsers/" + main.BrowserID

	t.Run("lifecycle", func(t *testing.T) { l.lifecycle(t, main, name) })

	if t.Failed() {
		return
	}

	var page *cdp

	var session string

	t.Run("CDP proxy", func(t *testing.T) { page, session = l.cdpProxy(ctx, t, main) })

	if t.Failed() || page == nil {
		return
	}

	defer func() { page.close() }()

	t.Run("live view and takeover", func(t *testing.T) {
		page, session = l.liveView(ctx, t, main, page)
	})

	if t.Failed() || page == nil {
		return
	}

	t.Run("profiles", func(t *testing.T) {
		// State that a profile keeps: a cookie and a local storage entry.
		_, err := page.eval(ctx, session,
			`document.cookie = "`+cookieProbe+`; max-age=86400; path=/"; localStorage.setItem("agentbox_probe", "stored"); 1`)
		if err != nil {
			t.Fatalf("set the cookie: %v", err)
		}

		page.close()

		profile := fmt.Sprintf("live-%d", time.Now().Unix())

		r := call(t, http.MethodPost, browserURL+":stop", l.alice(t), fmt.Sprintf(`{"saveProfile":%q}`, profile))
		if r.status != http.StatusOK || decodeBrowser(t, r).State != "BROWSER_STATE_STOPPED" {
			t.Fatalf("stop with saveProfile: status %d: %s", r.status, r.body)
		}

		// A profile that was never saved is not created by a start.
		r = call(t, http.MethodPost, l.base+"/v1/browsers", l.alice(t), `{"profile":"never-saved"}`)
		if r.status != http.StatusNotFound {
			t.Errorf("start with an unknown profile: status %d: %s", r.status, r.body)
		}

		// Another principal has no profile of this name.
		r = call(t, http.MethodPost, l.base+"/v1/browsers", l.bob(t), fmt.Sprintf(`{"profile":%q}`, profile))
		if r.status != http.StatusNotFound {
			t.Errorf("another principal starting with alice's profile name: status %d: %s", r.status, r.body)
		}

		restored := l.startBrowser(t, fmt.Sprintf(`{"profile":%q}`, profile))

		c, status, err := dialCDP(ctx, wsURL(l.base, restored.BrowserID), l.alice(t), nil)
		if err != nil {
			t.Fatalf("CDP to the restored browser: status %d", status)
		}

		defer c.close()

		s, err := c.page(ctx)
		if err != nil {
			t.Fatal(err)
		}

		err = c.open(ctx, s, "https://example.com/")
		if err != nil {
			t.Fatal(err)
		}

		got, err := c.eval(ctx, s, `document.cookie + " | " + localStorage.getItem("agentbox_probe")`)
		if err != nil {
			t.Fatal(err)
		}

		t.Logf("restored from the profile: cookie kept=%v, local storage kept=%v",
			strings.Contains(got, cookieProbe), strings.HasSuffix(got, "| stored"))

		if !strings.Contains(got, cookieProbe) {
			t.Errorf("the cookie did not survive the profile: %q", got)
		}
	})
}

func wsURL(base, browserID string) string {
	return "ws://" + strings.TrimPrefix(base, "http://") + "/v1/browsers/" + browserID + "/cdp"
}

func (l *liveBrowsers) lifecycle(t *testing.T, main browserView, name string) {
	t.Helper()

	browserURL := l.base + "/v1/browsers/" + main.BrowserID

	if main.State != "BROWSER_STATE_READY" || main.Control != "BROWSER_CONTROL_AGENT" || main.Name != name {
		t.Errorf("a started browser: %+v", main)
	}

	if ttl := time.Until(main.ExpireTime); ttl > browserSessionTTL || ttl < browserSessionTTL-time.Minute {
		t.Errorf("expireTime is %s away, want about %s", ttl, browserSessionTTL)
	}

	// The same name again: the same browser, and no second session at AWS.
	again := call(t, http.MethodPost, l.base+"/v1/browsers", l.alice(t), fmt.Sprintf(`{"name":%q}`, name))
	if again.status != http.StatusOK || decodeBrowser(t, again).BrowserID != main.BrowserID {
		t.Errorf("the same name must return the same browser: status %d: %s", again.status, again.body)
	}

	other := call(t, http.MethodPost, l.base+"/v1/browsers", l.alice(t), fmt.Sprintf(`{"name":%q,"profile":"p"}`, name))
	if other.status != http.StatusConflict {
		t.Errorf("the same name with other parameters must be 409: status %d: %s", other.status, other.body)
	}

	mine := l.sessions(t)
	if len(mine) != 1 {
		t.Fatalf("want one AgentCore session after a repeated start, got %d", len(mine))
	}

	got, err := l.data.GetBrowserSession(context.Background(), &bedrockagentcore.GetBrowserSessionInput{
		BrowserIdentifier: aws.String(liveBrowserID), SessionId: mine[0].SessionId,
	})
	if err != nil {
		t.Fatalf("GetBrowserSession: %v", err)
	}

	if aws.ToInt32(got.SessionTimeoutSeconds) != int32(browserSessionTTL/time.Second) || got.ViewPort == nil ||
		aws.ToInt32(got.ViewPort.Width) != 1456 || aws.ToInt32(got.ViewPort.Height) != 819 {
		t.Errorf("the AgentCore session: timeout %ds, viewport %+v",
			aws.ToInt32(got.SessionTimeoutSeconds), got.ViewPort)
	}

	// The session name is agentbox's, never the caller's.
	if strings.Contains(aws.ToString(got.Name), name) {
		t.Errorf("the AgentCore session name contains the caller's name")
	}

	r := call(t, http.MethodGet, browserURL, l.alice(t), "")
	if r.status != http.StatusOK || decodeBrowser(t, r).State != "BROWSER_STATE_READY" {
		t.Errorf("get: status %d: %s", r.status, r.body)
	}

	r = call(t, http.MethodGet, l.base+"/v1/browsers", l.alice(t), "")
	if r.status != http.StatusOK || !bytes.Contains(r.body, []byte(main.BrowserID)) {
		t.Errorf("list: status %d: %s", r.status, r.body)
	}

	// Nothing the API returns names the AWS session.
	if bytes.Contains(r.body, []byte(aws.ToString(mine[0].SessionId))) {
		t.Errorf("the list holds the AgentCore session id")
	}

	// Another principal: 404 everywhere, and an empty list.
	for _, r := range []reply{
		call(t, http.MethodGet, browserURL, l.bob(t), ""),
		call(t, http.MethodPost, browserURL+":stop", l.bob(t), "{}"),
		call(t, http.MethodPost, browserURL+":connect", l.bob(t), "{}"),
		call(t, http.MethodPost, browserURL+":ticket", l.bob(t), "{}"),
		call(t, http.MethodPost, browserURL+":liveView", l.bob(t), "{}"),
	} {
		if r.status != http.StatusNotFound {
			t.Errorf("another principal must get 404: status %d: %s", r.status, r.body)
		}
	}

	r = call(t, http.MethodGet, l.base+"/v1/browsers", l.bob(t), "")
	if r.status != http.StatusOK || bytes.Contains(r.body, []byte(main.BrowserID)) {
		t.Errorf("another principal's list: status %d: %s", r.status, r.body)
	}

	// A token without browser:cdp cannot get the address.
	r = call(t, http.MethodPost, browserURL+":connect", l.is.token(t, l.base, "alice", "browser:use"), "{}")
	if r.status != http.StatusForbidden {
		t.Errorf("connect without browser:cdp: status %d: %s", r.status, r.body)
	}

	// The quota is two browsers: a third is refused and starts nothing.
	second := call(t, http.MethodPost, l.base+"/v1/browsers", l.alice(t), "{}")
	if second.status != http.StatusOK {
		t.Fatalf("a second browser: status %d: %s", second.status, second.body)
	}

	secondID := decodeBrowser(t, second).BrowserID

	third := call(t, http.MethodPost, l.base+"/v1/browsers", l.alice(t), "{}")
	if third.status != http.StatusTooManyRequests {
		t.Errorf("a third browser must be 429: status %d: %s", third.status, third.body)
	}

	if n := len(l.sessions(t)); n != 2 {
		t.Errorf("want two AgentCore sessions at the quota, got %d", n)
	}

	for range 2 { // stopping twice is fine
		r = call(t, http.MethodPost, l.base+"/v1/browsers/"+secondID+":stop", l.alice(t), "{}")
		if r.status != http.StatusOK || decodeBrowser(t, r).State != "BROWSER_STATE_STOPPED" {
			t.Errorf("stop: status %d: %s", r.status, r.body)
		}
	}

	if n := len(l.sessions(t)); n != 1 {
		t.Errorf("want one AgentCore session after the stop, got %d", n)
	}

	// The slot is free again.
	r = call(t, http.MethodPost, l.base+"/v1/browsers/"+secondID+":connect", l.alice(t), "{}")
	if r.status == http.StatusOK {
		t.Errorf("connect to a stopped browser: status %d: %s", r.status, r.body)
	}
}

// cdpProxy drives the browser through the proxy and returns a connection
// that is still open, attached to a page showing https://example.com/.
func (l *liveBrowsers) cdpProxy(ctx context.Context, t *testing.T, main browserView) (*cdp, string) {
	t.Helper()

	browserURL := l.base + "/v1/browsers/" + main.BrowserID

	r := call(t, http.MethodPost, browserURL+":connect", l.alice(t), "{}")

	var connect struct {
		CdpURL string `json:"cdpUrl"`
	}

	err := json.Unmarshal(r.body, &connect)
	if err != nil || r.status != http.StatusOK || connect.CdpURL != wsURL(l.base, main.BrowserID) {
		t.Fatalf("connect: status %d: %s", r.status, r.body)
	}

	// The MCP tool gives the same address, and nothing that is a credential.
	res, err := mcpSession(t, l.base, l.alice(t)).CallTool(ctx, &sdk.CallToolParams{
		Name: "browser_connect", Arguments: map[string]any{"browser_id": main.BrowserID},
	})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("browser_connect: %v %+v", err, res)
	}

	if text, ok := res.Content[0].(*sdk.TextContent); !ok || !strings.Contains(text.Text, connect.CdpURL) ||
		strings.Contains(text.Text, "ticket=") || strings.Contains(text.Text, "amazonaws") {
		t.Errorf("browser_connect: %+v", res.Content[0])
	}

	// No credential, a bad one, a foreign origin.
	for what, try := range map[string]struct {
		token  string
		header http.Header
		want   int
	}{
		"no token and no ticket": {"", nil, http.StatusUnauthorized},
		"an unknown ticket":      {"", nil, http.StatusUnauthorized},
		"another principal":      {l.bob(t), nil, http.StatusNotFound},
		"a foreign origin":       {l.alice(t), http.Header{"Origin": {"https://evil.example"}}, http.StatusForbidden},
	} {
		address := connect.CdpURL
		if what == "an unknown ticket" {
			address += "?ticket=" + strings.Repeat("0", 32)
		}

		c, status, err := dialCDP(ctx, address, try.token, try.header)
		if err == nil {
			c.close()
		}

		if status != try.want {
			t.Errorf("%s: want %d, got %d", what, try.want, status)
		}
	}

	// With the bearer header.
	began := time.Now()

	c, status, err := dialCDP(ctx, connect.CdpURL, l.alice(t), nil)
	if err != nil {
		t.Fatalf("CDP upgrade with a bearer token: status %d", status)
	}

	t.Logf("CDP upgrade through the proxy took %s", time.Since(began).Round(time.Millisecond))

	session, err := c.page(ctx)
	if err != nil {
		t.Fatal(err)
	}

	err = c.open(ctx, session, "https://example.com/")
	if err != nil {
		t.Fatal(err)
	}

	title, err := c.eval(ctx, session, "document.title")
	if err != nil || title != "Example Domain" {
		t.Errorf("document.title = %q, %v", title, err)
	}

	// A large frame from the browser: a screenshot.
	var shot struct {
		Data string `json:"data"`
	}

	err = c.send(ctx, session, "Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
	if err != nil {
		t.Fatalf("screenshot: %v", err)
	}

	png, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil || len(png) < 2000 || !bytes.HasPrefix(png, []byte("\x89PNG\r\n\x1a\n")) {
		t.Errorf("screenshot: %d bytes, %v", len(png), err)
	}

	// Large frames both ways: 4 MiB to the browser, 4 MiB back.
	const big = 4 << 20

	echoed, err := c.eval(ctx, session, `String("`+strings.Repeat("a", big)+`".length)`)
	if err != nil || echoed != fmt.Sprint(big) {
		t.Errorf("a %d-byte command: %q, %v", big, echoed, err)
	}

	long, err := c.eval(ctx, session, fmt.Sprintf(`"b".repeat(%d)`, big))
	if err != nil || len(long) != big {
		t.Errorf("a %d-byte result: %d bytes, %v", big, len(long), err)
	}

	t.Logf("example.com loaded, screenshot %d bytes, %d-byte frames both ways", len(png), big)

	// One connection per browser: a second upgrade is refused, with a token
	// and with a ticket, and the refused ticket is spent all the same.
	_, status, err = dialCDP(ctx, connect.CdpURL, l.alice(t), nil)
	if err == nil || status != http.StatusConflict {
		t.Errorf("a second CDP connection: want 409, got %d", status)
	}

	ticketURL := l.ticket(t, main.BrowserID)

	_, status, err = dialCDP(ctx, ticketURL, "", nil)
	if err == nil || status != http.StatusConflict {
		t.Errorf("a second CDP connection with a ticket: want 409, got %d", status)
	}

	c.close()

	// With a one-time ticket and no header. The lease of the connection
	// just closed is released when its proxy has wound down.
	var viaTicket *cdp

	fresh := l.ticket(t, main.BrowserID)

	for range 50 {
		viaTicket, status, err = dialCDP(ctx, fresh, "", nil)
		if err == nil || status != http.StatusConflict {
			break
		}

		time.Sleep(200 * time.Millisecond)

		fresh = l.ticket(t, main.BrowserID)
	}

	if err != nil {
		t.Fatalf("CDP upgrade with a ticket: status %d", status)
	}

	for what, spent := range map[string]string{"the ticket that connected": fresh, "the ticket that was refused": ticketURL} {
		other, status, err := dialCDP(ctx, spent, "", nil)
		if err == nil {
			other.close()
		}

		if status != http.StatusUnauthorized {
			t.Errorf("%s, presented again: want 401, got %d", what, status)
		}
	}

	session, err = viaTicket.page(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Normal use over time: the connection outlives several lease renewals.
	soak := 130 * time.Second

	if v := os.Getenv("AGENTBOX_LIVE_SOAK"); v != "" {
		soak, err = time.ParseDuration(v)
		if err != nil {
			t.Fatalf("AGENTBOX_LIVE_SOAK: %v", err)
		}
	}

	began = time.Now()
	commands := 0

	for time.Since(began) < soak {
		href, err := viaTicket.eval(ctx, session, "location.href")
		if err != nil || href != "https://example.com/" {
			t.Fatalf("after %s: location.href = %q, %v", time.Since(began).Round(time.Second), href, err)
		}

		commands++

		time.Sleep(10 * time.Second)
	}

	t.Logf("the ticket connection stayed usable for %s (%d commands)", time.Since(began).Round(time.Second), commands)

	return viaTicket, session
}

// ticket returns a CDP address with a one-time ticket. The caller must not
// log it.
func (l *liveBrowsers) ticket(t *testing.T, browserID string) string {
	t.Helper()

	r := call(t, http.MethodPost, l.base+"/v1/browsers/"+browserID+":ticket", l.alice(t), "{}")

	var out struct {
		CdpURL     string    `json:"cdpUrl"`
		ExpireTime time.Time `json:"expireTime"`
	}

	err := json.Unmarshal(r.body, &out)
	if err != nil || r.status != http.StatusOK {
		t.Fatalf("ticket: status %d", r.status)
	}

	u, err := url.Parse(out.CdpURL)
	if err != nil || u.Scheme+"://"+u.Host+u.Path != wsURL(l.base, browserID) || len(u.Query().Get("ticket")) != 32 ||
		len(u.Query()) != 1 {
		t.Fatalf("ticket: the address does not have the expected shape")
	}

	if ttl := time.Until(out.ExpireTime); ttl <= 0 || ttl > 61*time.Second {
		t.Errorf("ticket: valid for %s, want at most 60s", ttl)
	}

	return out.CdpURL
}

// liveView covers the view request, its redemption by the same person on
// the internal listener, and the takeover. page is an open CDP connection;
// the one returned replaces it.
func (l *liveBrowsers) liveView(ctx context.Context, t *testing.T, main browserView, page *cdp) (*cdp, string) {
	t.Helper()

	browserURL := l.base + "/v1/browsers/" + main.BrowserID

	// The agent asks. What it gets is a link to the view page.
	r := call(t, http.MethodPost, browserURL+":liveView", l.alice(t), "{}")

	var asked struct {
		ViewPageURL string `json:"viewPageUrl"`
	}

	err := json.Unmarshal(r.body, &asked)
	if err != nil || r.status != http.StatusOK {
		t.Fatalf("liveView: status %d", r.status)
	}

	ref, ok := strings.CutPrefix(asked.ViewPageURL, viewPageURL+"/view/")
	if !ok || len(ref) != 32 || bytes.Contains(r.body, []byte("amazonaws")) || bytes.Contains(r.body, []byte("X-Amz")) {
		t.Fatalf("liveView: the answer is not a bare link to the view page")
	}

	// The MCP tool: a link too, never an address.
	res, err := mcpSession(t, l.base, l.alice(t)).CallTool(ctx, &sdk.CallToolParams{
		Name: "browser_live_view", Arguments: map[string]any{"browser_id": main.BrowserID},
	})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("browser_live_view: %v", err)
	}

	if text, ok := res.Content[0].(*sdk.TextContent); !ok || !strings.Contains(text.Text, viewPageURL+"/view/") ||
		strings.Contains(text.Text, "amazonaws") || strings.Contains(text.Text, "X-Amz") {
		t.Errorf("browser_live_view returned something other than a link to the view page")
	}

	// The person signs in on the view page; its backend calls ViewService.
	person := func() string { return l.is.userToken(t, l.base, "alice", "browser:view") }
	view := l.certs.viewClient(t, l.internalAddr, person(), true, false)

	// Nobody else can see or redeem the request: another person, the agent
	// itself, a person without the scope.
	for who, token := range map[string]string{
		"another person":            l.is.userToken(t, l.base, "bob", "browser:view"),
		"the agent that asked":      l.alice(t),
		"the person, without scope": l.is.userToken(t, l.base, "alice", "browser:use"),
	} {
		c := l.certs.viewClient(t, l.internalAddr, token, true, false)

		_, err = c.GetLiveViewRequest(ctx, &agentboxv1.GetLiveViewRequestRequest{Ref: ref})
		if who != "the person, without scope" && connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("%s reading the request: want NotFound, got %v", who, connect.CodeOf(err))
		}

		_, err = c.RedeemLiveView(ctx, &agentboxv1.RedeemLiveViewRequest{Ref: ref})
		if err == nil {
			t.Errorf("%s redeemed the request", who)
		}
	}

	info, err := view.GetLiveViewRequest(ctx, &agentboxv1.GetLiveViewRequestRequest{Ref: ref})
	if err != nil || info.GetBrowserName() != main.Name || info.GetEnvironment() != "browser" {
		t.Fatalf("GetLiveViewRequest: %v", connect.CodeOf(err))
	}

	redeemed, err := view.RedeemLiveView(ctx, &agentboxv1.RedeemLiveViewRequest{Ref: ref})
	if err != nil {
		t.Fatalf("RedeemLiveView: %v", connect.CodeOf(err))
	}

	l.checkLiveViewURL(ctx, t, redeemed)

	_, err = view.RedeemLiveView(ctx, &agentboxv1.RedeemLiveViewRequest{Ref: ref})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("a second redemption: want NotFound, got %v", connect.CodeOf(err))
	}

	// Takeover. The agent's CDP connection is dropped and new ones refused.
	handle := redeemed.GetControlHandle()

	stranger := l.certs.viewClient(t, l.internalAddr, l.is.userToken(t, l.base, "bob", "browser:view"), true, false)

	_, err = stranger.SetBrowserControl(ctx, &agentboxv1.SetBrowserControlRequest{
		ControlHandle: handle, Control: agentboxv1.ViewControl_VIEW_CONTROL_HUMAN,
	})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("another person using the control handle: want NotFound, got %v", connect.CodeOf(err))
	}

	began := time.Now()

	set, err := view.SetBrowserControl(ctx, &agentboxv1.SetBrowserControlRequest{
		ControlHandle: handle, Control: agentboxv1.ViewControl_VIEW_CONTROL_HUMAN,
	})
	if err != nil || set.GetControl() != agentboxv1.ViewControl_VIEW_CONTROL_HUMAN {
		t.Fatalf("SetBrowserControl(HUMAN): %v", connect.CodeOf(err))
	}

	t.Logf("takeover confirmed by AWS in %s", time.Since(began).Round(time.Millisecond))

	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	_, _, err = page.conn.Read(rctx)

	rcancel()

	var closed websocket.CloseError
	if !errors.As(err, &closed) || closed.Code != websocket.StatusPolicyViolation {
		t.Errorf("the agent's CDP connection after the takeover: %v", err)
	} else {
		t.Logf("the agent's CDP connection was closed: %d %q", closed.Code, closed.Reason)
	}

	r = call(t, http.MethodGet, browserURL, l.alice(t), "")
	if decodeBrowser(t, r).Control != "BROWSER_CONTROL_HUMAN" {
		t.Errorf("the browser is not reported as under human control: %s", r.body)
	}

	r = call(t, http.MethodPost, browserURL+":connect", l.alice(t), "{}")
	if r.status != http.StatusBadRequest || !bytes.Contains(r.body, []byte("failed_precondition")) {
		t.Errorf("connect during the takeover: status %d: %s", r.status, r.body)
	}

	_, status, err := dialCDP(ctx, wsURL(l.base, main.BrowserID), l.alice(t), nil)
	if err == nil || status != http.StatusUnprocessableEntity {
		t.Errorf("a CDP upgrade during the takeover: want 422, got %d", status)
	}

	// AWS agrees: the automation stream of the session is disabled.
	l.wantAutomation(ctx, t, types.AutomationStreamStatusDisabled)

	// Hand back. The handle outlives its Live View address for this.
	set, err = view.SetBrowserControl(ctx, &agentboxv1.SetBrowserControlRequest{
		ControlHandle: handle, Control: agentboxv1.ViewControl_VIEW_CONTROL_AGENT,
	})
	if err != nil || set.GetControl() != agentboxv1.ViewControl_VIEW_CONTROL_AGENT {
		t.Fatalf("SetBrowserControl(AGENT): %v", connect.CodeOf(err))
	}

	l.wantAutomation(ctx, t, types.AutomationStreamStatusEnabled)

	c, status, err := dialCDP(ctx, wsURL(l.base, main.BrowserID), l.alice(t), nil)
	if err != nil {
		t.Fatalf("a CDP upgrade after the hand-back: status %d", status)
	}

	session, err := c.page(ctx)
	if err != nil {
		t.Fatal(err)
	}

	href, err := c.eval(ctx, session, "location.href")
	if err != nil || href != "https://example.com/" {
		t.Errorf("the page after the hand-back: %q, %v", href, err)
	}

	return c, session
}

// checkLiveViewURL asserts on the shape of a redeemed Live View address and
// asks AWS whether it accepts the signature. It never logs the address.
func (l *liveBrowsers) checkLiveViewURL(ctx context.Context, t *testing.T, redeemed *agentboxv1.RedeemLiveViewResponse) {
	t.Helper()

	u, err := url.Parse(redeemed.GetLiveViewUrl())
	if err != nil {
		t.Fatal("the Live View address does not parse")
	}

	q := u.Query()

	if u.Scheme != "https" || !strings.HasPrefix(u.Host, "bedrock-agentcore.") ||
		!strings.HasPrefix(u.Path, "/browser-streams/"+liveBrowserID+"/sessions/") ||
		!strings.HasSuffix(u.Path, "/live-view") || q.Get("X-Amz-Signature") == "" ||
		q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		t.Errorf("the Live View address does not have the expected shape")
	}

	if q.Get("X-Amz-Expires") != fmt.Sprint(int(liveViewTTL/time.Second)) {
		t.Errorf("the Live View address is valid for %ss, want %s", q.Get("X-Amz-Expires"), liveViewTTL)
	}

	if ttl := time.Until(redeemed.GetExpireTime().AsTime()); ttl <= 0 || ttl > liveViewTTL+time.Second {
		t.Errorf("expireTime is %s away, want at most %s", ttl, liveViewTTL)
	}

	if redeemed.GetViewportWidth() != 1456 || redeemed.GetViewportHeight() != 819 || len(redeemed.GetControlHandle()) != 32 {
		t.Errorf("viewport %dx%d, control handle of %d characters",
			redeemed.GetViewportWidth(), redeemed.GetViewportHeight(), len(redeemed.GetControlHandle()))
	}

	// The first thing a DCV client does with the address: a WebSocket
	// upgrade of <address path>/auth with the same query and subprotocol dcv.
	u.Scheme = "wss"
	u.Path += "/auth"

	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{Subprotocols: []string{"dcv"}})
	if err == nil {
		_ = conn.CloseNow()
	}

	status := 0
	if resp != nil {
		status = resp.StatusCode
	}

	t.Logf("AWS answered the upgrade of the redeemed Live View address with %d", status)

	if status != http.StatusSwitchingProtocols {
		t.Errorf("AWS did not accept the Live View address: http status %d", status)
	}
}

// wantAutomation checks the automation stream status of the one session of
// this run at AWS.
func (l *liveBrowsers) wantAutomation(ctx context.Context, t *testing.T, want types.AutomationStreamStatus) {
	t.Helper()

	mine := l.sessions(t)
	if len(mine) != 1 {
		t.Fatalf("want one AgentCore session, got %d", len(mine))
	}

	got, err := l.data.GetBrowserSession(ctx, &bedrockagentcore.GetBrowserSessionInput{
		BrowserIdentifier: aws.String(liveBrowserID), SessionId: mine[0].SessionId,
	})
	if err != nil || got.Streams == nil || got.Streams.AutomationStream == nil {
		t.Fatalf("GetBrowserSession: %v", err)
	}

	if got.Streams.AutomationStream.StreamStatus != want {
		t.Errorf("the automation stream at AWS is %s, want %s", got.Streams.AutomationStream.StreamStatus, want)
	}
}

// sweep runs after the browsers were stopped through the API. Any session
// of this run that is still running is a failure, and is stopped. The
// profiles of this run are deleted.
func (l *liveBrowsers) sweep(t *testing.T) {
	t.Helper()

	ctx := context.Background()

	left := l.sessions(t)
	if len(left) > 0 {
		t.Errorf("%d AgentCore sessions of this run were still running after the test", len(left))
	}

	for _, s := range left {
		_, err := l.data.StopBrowserSession(ctx, &bedrockagentcore.StopBrowserSessionInput{
			BrowserIdentifier: aws.String(liveBrowserID), SessionId: s.SessionId,
		})
		if err != nil {
			t.Errorf("sweep: StopBrowserSession: %v", err)
		}
	}

	profiles, err := l.control.ListBrowserProfiles(ctx, &bedrockagentcorecontrol.ListBrowserProfilesInput{
		MaxResults: aws.Int32(100),
	})
	if err != nil {
		t.Errorf("sweep: ListBrowserProfiles: %v", err)

		return
	}

	for _, p := range profiles.ProfileSummaries {
		if !strings.HasPrefix(aws.ToString(p.Name), "abp_") || p.CreatedAt == nil || p.CreatedAt.Before(l.since) {
			continue
		}

		_, err := l.control.DeleteBrowserProfile(ctx, &bedrockagentcorecontrol.DeleteBrowserProfileInput{
			ProfileId: p.ProfileId,
		})
		if err != nil {
			t.Errorf("sweep: DeleteBrowserProfile: %v", err)
		} else {
			t.Logf("sweep: deleted the profile of this run")
		}
	}

	if n := len(l.sessions(t)); n != 0 {
		t.Errorf("sweep: %d sessions of this run are still running", n)
	} else {
		t.Logf("sweep: no AgentCore browser session of this run is running")
	}
}
