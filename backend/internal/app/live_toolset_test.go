package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/config"
)

// The live tests of toolsets and managed agents need what a development key
// cannot give: AgentCore fetches the relay's discovery document and key set
// from the public address of a deployment, so the relay tokens of the test
// server must be signed with that deployment's KMS key and carry its issuer.
// The process credentials must be allowed kms:Sign and kms:GetPublicKey on it.
//
//	AGENTBOX_LIVE_RELAY_ISSUER     the deployed relay issuer, e.g. https://agentbox.example.com/relay
//	AGENTBOX_LIVE_RELAY_KMS_KEY    the id or ARN of its signing key
//	AGENTBOX_LIVE_RELAY_ALGORITHM  RS256 (default) or ES256
const (
	envRelayIssuer    = "AGENTBOX_LIVE_RELAY_ISSUER"
	envRelayKMSKey    = "AGENTBOX_LIVE_RELAY_KMS_KEY"
	envRelayAlgorithm = "AGENTBOX_LIVE_RELAY_ALGORITHM"
)

// Where the process cannot sign with that key (a key policy usually allows the
// pod role alone), the same tests run against the deployed agentbox instead:
// its configuration must already hold the toolset or agent, and the tokens
// come from commands that print one access token for agentbox on stdout.
//
//	AGENTBOX_LIVE_URL                the deployed agentbox, e.g. https://agentbox.example.com
//	AGENTBOX_LIVE_TOKEN_CMD          prints a token with toolset:use and agent:use
//	AGENTBOX_LIVE_NOSCOPE_TOKEN_CMD  optional: prints a token without those scopes (403 checks)
//	AGENTBOX_LIVE_OTHER_TOKEN_CMD    optional: prints a token of another principal with the
//	                                 scopes (the 404 checks across principals)
//	AGENTBOX_LIVE_TOOLSET            the toolset's name there (default demo)
//	AGENTBOX_LIVE_AGENT              the agent's name there (default assistant)
//
//	AGENTBOX_LIVE=1 AGENTBOX_LIVE_URL=https://agentbox.example.com \
//	  AGENTBOX_LIVE_TOKEN_CMD="deploy/live/get-token.sh delegated" \
//	  AGENTBOX_LIVE_NOSCOPE_TOKEN_CMD="deploy/live/get-token.sh user" \
//	  AGENTBOX_LIVE_GATEWAY_TOOL=agentbox-demo-tools___echo AGENTBOX_LIVE_GATEWAY_TOOL_ARGS='{"text":"hi"}' \
//	  go test -count=1 -run 'TestLive(Toolset|Agent)' ./internal/app/
//
// Commands run from the repository root. A token is never logged.
const (
	envLiveURL         = "AGENTBOX_LIVE_URL"
	envTokenCmd        = "AGENTBOX_LIVE_TOKEN_CMD"
	envNoScopeTokenCmd = "AGENTBOX_LIVE_NOSCOPE_TOKEN_CMD"
	envOtherTokenCmd   = "AGENTBOX_LIVE_OTHER_TOKEN_CMD"
)

// liveTarget is the agentbox under test: a local server with the deployed
// relay key, or a deployment.
type liveTarget struct {
	base string
	// deployed is true when base is a deployment: its configuration is not
	// the test's, so the checks that need a second configured name are
	// skipped.
	deployed bool
	// token is a token with the scopes of the capability; noScope one
	// without them; other one of a second principal with them. The last two
	// are "" when the deployment's issuer cannot provide them.
	token, noScope, other string
}

// tokenFrom runs a token command from the repository root and returns the
// token it prints.
func tokenFrom(t *testing.T, name string) string {
	t.Helper()

	line := os.Getenv(name)
	if line == "" {
		return ""
	}

	cmd := exec.CommandContext(context.Background(), "sh", "-c", line)
	cmd.Dir = filepath.Join("..", "..", "..")

	out, err := cmd.Output()
	if err != nil {
		// The output may hold a token; only the failure is reported.
		t.Fatalf("%s failed: %v", name, err)
	}

	token := strings.TrimSpace(string(out))
	if strings.Count(token, ".") != 2 {
		t.Fatalf("%s did not print one JWT", name)
	}

	return token
}

// deployedTarget returns the deployment named by AGENTBOX_LIVE_URL, or nil.
func deployedTarget(t *testing.T) *liveTarget {
	t.Helper()

	base := strings.TrimRight(os.Getenv(envLiveURL), "/")
	if os.Getenv("AGENTBOX_LIVE") != "1" || base == "" {
		return nil
	}

	token := tokenFrom(t, envTokenCmd)
	if token == "" {
		t.Skipf("set %s", envTokenCmd)
	}

	return &liveTarget{
		base: base, deployed: true, token: token,
		noScope: tokenFrom(t, envNoScopeTokenCmd), other: tokenFrom(t, envOtherTokenCmd),
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}

	return fallback
}

// liveNeeds skips unless AGENTBOX_LIVE=1 and every named variable is set, and
// returns their values in order.
func liveNeeds(t *testing.T, vars ...string) []string {
	t.Helper()

	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to call real AWS")
	}

	out := make([]string, 0, len(vars))

	for _, name := range vars {
		v := os.Getenv(name)
		if v == "" {
			t.Skipf("set %s", name)
		}

		out = append(out, v)
	}

	return out
}

// startLiveRelay runs the server with the deployed relay issuer and signing
// key, the given policy and the given top-level sections (toolsets, agents).
// Inbound tokens come from the local issuer: which authorization server
// vouched for the caller makes no difference to the hop under test.
func startLiveRelay(t *testing.T, is *issuer, policyText, sections string) string {
	t.Helper()

	relayIssuer, key := os.Getenv(envRelayIssuer), os.Getenv(envRelayKMSKey)

	alg := os.Getenv(envRelayAlgorithm)
	if alg == "" {
		alg = "RS256"
	}

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}

	httpAddr := freeAddr(t)
	base := "http://" + strings.Replace(httpAddr, "127.0.0.1", "localhost", 1)

	ab, err := config.Parse(fmt.Appendf(nil, `
server:
  public_url: %q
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
relay: {issuer: %q, kms_key_id: %q, algorithm: %q}
aws: {region: %q, credential_mode: ambient}
%s
`, base, is.URL, is.URL+"/.well-known/openid-configuration", policyText, relayIssuer, key, alg, region, sections))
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
				return base
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal("the server did not become healthy")

	return ""
}

// relayKeyIsPublished fails unless the key the test server signs with is in
// the key set the deployed issuer publishes: without that AgentCore rejects
// every relay token and each later failure would only say "unavailable".
func relayKeyIsPublished(t *testing.T, base string) {
	t.Helper()

	kids := func(url string) map[string]bool {
		res, err := http.Get(url) //nolint:noctx // a probe in a test
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}

		defer func() { _ = res.Body.Close() }()

		var set struct {
			Keys []struct {
				Kid string `json:"kid"`
			} `json:"keys"`
		}

		err = json.NewDecoder(res.Body).Decode(&set)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}

		out := map[string]bool{}
		for _, k := range set.Keys {
			out[k.Kid] = true
		}

		return out
	}

	published := kids(strings.TrimRight(os.Getenv(envRelayIssuer), "/") + "/jwks.json")

	// The local server serves its key set under the path of the issuer URL.
	path := "/relay/jwks.json"
	if i := strings.Index(strings.TrimPrefix(os.Getenv(envRelayIssuer), "https://"), "/"); i >= 0 {
		path = strings.TrimRight(strings.TrimPrefix(os.Getenv(envRelayIssuer), "https://")[i:], "/") + "/jwks.json"
	}

	for kid := range kids(base + path) {
		if !published[kid] {
			t.Fatalf("the signing key (kid %s) is not in the key set the deployed relay issuer publishes", kid)
		}
	}
}

// rpc posts one JSON-RPC request to a toolset endpoint and returns the HTTP
// status and the JSON-RPC message of the answer, whether it came as JSON or
// as an event stream.
func rpc(t *testing.T, url, token, method, params string) (int, map[string]any) {
	t.Helper()

	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	raw, _ := io.ReadAll(res.Body)

	text := string(raw)
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		text = ""

		for line := range strings.SplitSeq(string(raw), "\n") {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				text += strings.TrimSpace(data)
			}
		}
	}

	var msg map[string]any

	_ = json.Unmarshal([]byte(text), &msg)
	if msg == nil {
		t.Logf("%s: status %d, body %q", method, res.StatusCode, raw)
	}

	return res.StatusCode, msg
}

// TestLiveToolset drives a real AgentCore Gateway through agentbox
// (docs/architecture.zh.md §6.4, §12 items 4 and 5). The gateway's inbound
// authorizer must trust the deployed relay issuer and the audience given here.
//
//	AGENTBOX_LIVE_GATEWAY_URL           the gateway's MCP endpoint (local server only)
//	AGENTBOX_LIVE_GATEWAY_AUDIENCE      the audience its authorizer allows (local server only)
//	AGENTBOX_LIVE_GATEWAY_TOOL          a tool the gateway's Policy permits, called with
//	AGENTBOX_LIVE_GATEWAY_TOOL_ARGS     these arguments (JSON object, default {})
//	AGENTBOX_LIVE_GATEWAY_DENIED_TOOL   optional: a tool the gateway's Policy denies, called with
//	AGENTBOX_LIVE_GATEWAY_DENIED_ARGS   these arguments (default: the arguments above)
//	AGENTBOX_LIVE_GATEWAY_POLICY_SESSION  optional: "true" sends a policy session id
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -count=1 -run TestLiveToolset ./internal/app/
func TestLiveToolset(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	args := envOr("AGENTBOX_LIVE_GATEWAY_TOOL_ARGS", "{}")

	target := deployedTarget(t)
	name := envOr("AGENTBOX_LIVE_TOOLSET", "demo")

	var tool string

	if target != nil {
		tool = liveNeeds(t, "AGENTBOX_LIVE_GATEWAY_TOOL")[0]
	} else {
		env := liveNeeds(t, envRelayIssuer, envRelayKMSKey,
			"AGENTBOX_LIVE_GATEWAY_URL", "AGENTBOX_LIVE_GATEWAY_AUDIENCE", "AGENTBOX_LIVE_GATEWAY_TOOL")
		gatewayURL, audience := env[2], env[3]
		tool, name = env[4], "demo"

		policySession := os.Getenv("AGENTBOX_LIVE_GATEWAY_POLICY_SESSION") == "true"

		is := newIssuer(t)
		// "demo" is permitted; "locked" is the same gateway under a name no
		// policy permits, so a refusal there is agentbox's and costs no call.
		base := startLiveRelay(t, is,
			`permit (principal, action == Action::"toolset:call", resource == Toolset::"demo");`,
			fmt.Sprintf(`toolsets:
  - {name: demo, url: %q, audience: %q, policy_session: %t}
  - {name: locked, url: %q, audience: %q}
`, gatewayURL, audience, policySession, gatewayURL, audience))

		relayKeyIsPublished(t, base)

		target = &liveTarget{
			base: base, token: is.token(t, base, "alice", "toolset:use"), noScope: is.token(t, base, "alice", "box:use"),
		}
	}

	base, token := target.base, target.token
	endpoint := base + "/mcp/toolsets/" + name

	t.Run("tools/list", func(t *testing.T) {
		status, msg := rpc(t, endpoint, token, "tools/list", "{}")
		if status != http.StatusOK {
			t.Fatalf("status %d: %v", status, msg)
		}

		result, _ := msg["result"].(map[string]any)
		tools, _ := result["tools"].([]any)

		found := false

		for _, raw := range tools {
			entry, _ := raw.(map[string]any)
			if entry["name"] == tool {
				found = true
			}
		}

		if !found {
			t.Errorf("tools/list does not name %q: %v", tool, msg)
		}

		t.Logf("tools/list returned %d tools", len(tools))
	})

	t.Run("tools/call", func(t *testing.T) {
		status, msg := rpc(t, endpoint, token, "tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, tool, args))
		if status != http.StatusOK {
			t.Fatalf("status %d: %v", status, msg)
		}

		result, _ := msg["result"].(map[string]any)
		if result == nil || result["isError"] == true {
			t.Errorf("tools/call %s: %v", tool, msg)
		}

		t.Logf("tools/call %s: %v", tool, result["content"])
	})

	t.Run("an MCP client", func(t *testing.T) {
		client := sdk.NewClient(&sdk.Implementation{Name: "agentbox-e2e", Version: "1"}, nil)

		session, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
			Endpoint:   endpoint,
			HTTPClient: &http.Client{Transport: bearer{token: token}},
		}, nil)
		if err != nil {
			t.Fatalf("MCP connect: %v", err)
		}

		defer func() { _ = session.Close() }()

		if !toolNames(t, session)[tool] {
			t.Errorf("the MCP client does not see %q", tool)
		}

		var arguments map[string]any

		_ = json.Unmarshal([]byte(args), &arguments)

		res, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: arguments})
		if err != nil || res.IsError {
			t.Errorf("CallTool %s: %v %+v", tool, err, res)
		}
	})

	if denied := os.Getenv("AGENTBOX_LIVE_GATEWAY_DENIED_TOOL"); denied != "" {
		t.Run("the gateway's Policy denies a tool", func(t *testing.T) {
			status, msg := rpc(t, endpoint, token, "tools/call",
				fmt.Sprintf(`{"name":%q,"arguments":%s}`, denied, envOr("AGENTBOX_LIVE_GATEWAY_DENIED_ARGS", args)))

			// The gateway reports a Policy denial inside the MCP answer.
			result, _ := msg["result"].(map[string]any)
			if status == http.StatusOK && msg["error"] == nil && (result == nil || result["isError"] != true) {
				t.Errorf("tools/call %s was not denied: status %d: %v", denied, status, msg)
			}

			t.Logf("denied call: status %d: %v", status, msg)
		})
	}

	t.Run("a token without toolset:use is 403", func(t *testing.T) {
		if target.noScope == "" {
			t.Skipf("set %s", envNoScopeTokenCmd)
		}

		status, msg := rpc(t, endpoint, target.noScope, "tools/list", "{}")
		if status != http.StatusForbidden {
			t.Errorf("status %d: %v", status, msg)
		}
	})

	t.Run("a toolset no policy permits is 403", func(t *testing.T) {
		if target.deployed {
			t.Skip("needs a toolset the deployment's policy does not permit")
		}

		status, msg := rpc(t, base+"/mcp/toolsets/locked", token, "tools/list", "{}")
		if status != http.StatusForbidden {
			t.Errorf("status %d: %v", status, msg)
		}
	})

	t.Run("an unknown toolset is 404", func(t *testing.T) {
		status, msg := rpc(t, base+"/mcp/toolsets/no-such-toolset", token, "tools/list", "{}")
		if status != http.StatusNotFound {
			t.Errorf("status %d: %v", status, msg)
		}
	})

	t.Run("no token is 401", func(t *testing.T) {
		r := call(t, http.MethodPost, endpoint, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		if r.status != http.StatusUnauthorized {
			t.Errorf("status %d: %s", r.status, r.body)
		}
	})
}
