package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// invocation is what one POST /v1/agents/{name}:invoke returned.
type invocation struct {
	status       int
	conversation string
	text         string
	pieces       int
	stopReason   string
	failure      string
	raw          string
	firstText    time.Duration
	total        time.Duration
}

// invokeAgent calls the REST route and reads the streamed events.
func invokeAgent(t *testing.T, base, token, name, message, conversation string) invocation {
	t.Helper()

	body, _ := json.Marshal(map[string]string{"message": message, "conversation": conversation})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		base+"/v1/agents/"+name+":invoke", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	begin := time.Now()

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	out := invocation{status: res.StatusCode}

	var all bytes.Buffer

	dec := json.NewDecoder(io.TeeReader(res.Body, &all))

	for {
		var msg struct {
			Result struct {
				Conversation string `json:"conversation"`
				Text         string `json:"text"`
				Done         *struct {
					StopReason string `json:"stopReason"`
					Error      string `json:"error"`
				} `json:"done"`
			} `json:"result"`
		}

		if dec.Decode(&msg) != nil {
			break
		}

		if msg.Result.Conversation != "" {
			out.conversation = msg.Result.Conversation
		}

		if msg.Result.Text != "" {
			if out.pieces == 0 {
				out.firstText = time.Since(begin)
			}

			out.pieces++
			out.text += msg.Result.Text
		}

		if msg.Result.Done != nil {
			out.stopReason, out.failure = msg.Result.Done.StopReason, msg.Result.Done.Error
		}
	}

	_, _ = io.Copy(&all, res.Body)
	out.raw = all.String()
	out.total = time.Since(begin)

	return out
}

// a2aCall posts one JSON-RPC request to an agent's A2A endpoint.
func a2aCall(t *testing.T, base, token, name, method string, params any) (int, map[string]any) {
	t.Helper()

	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": params})
	r := call(t, http.MethodPost, base+"/a2a/agents/"+name, token, string(body))

	var msg map[string]any

	_ = json.Unmarshal(r.body, &msg)

	return r.status, msg
}

// TestLiveAgent drives a real AgentCore Harness through agentbox
// (docs/architecture.zh.md §6.5, §12 item 23): REST, the MCP tool and A2A.
// The harness's inbound authorizer must trust the deployed relay issuer and
// the audience given here, and the harness should keep the turns of a session
// (memory enabled). It makes about eight model invocations.
//
//	AGENTBOX_LIVE_HARNESS_ARN       the harness (local server only)
//	AGENTBOX_LIVE_HARNESS_AUDIENCE  the audience its authorizer allows (local server only)
//
// Against a deployment (AGENTBOX_LIVE_URL, see live_toolset_test.go) the agent
// is the one configured there, AGENTBOX_LIVE_AGENT.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -count=1 -run TestLiveAgent ./internal/app/
func TestLiveAgent(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	target := deployedTarget(t)
	name := envOr("AGENTBOX_LIVE_AGENT", "assistant")

	if target == nil {
		env := liveNeeds(t, envRelayIssuer, envRelayKMSKey, "AGENTBOX_LIVE_HARNESS_ARN", "AGENTBOX_LIVE_HARNESS_AUDIENCE")
		arn, audience := env[2], env[3]
		name = "assistant"

		is := newIssuer(t)
		// "locked" is the same harness under a name no policy permits.
		base := startLiveRelay(t, is,
			`permit (principal, action == Action::"agent:invoke", resource == Agent::"assistant");`,
			fmt.Sprintf(`agents:
  - name: assistant
    description: A concise assistant.
    harness_arn: %q
    audience: %q
    skills: [{id: chat, name: Chat, description: Answers questions.}]
  - {name: locked, harness_arn: %q, audience: %q}
`, arn, audience, arn, audience))

		relayKeyIsPublished(t, base)

		target = &liveTarget{
			base: base, token: is.token(t, base, "alice", "agent:use"),
			noScope: is.token(t, base, "alice", "box:use"), other: is.token(t, base, "bob", "agent:use"),
		}
	}

	base, alice, bob := target.base, target.token, target.other

	var conversation string

	t.Run("REST: a streamed answer", func(t *testing.T) {
		got := invokeAgent(t, base, alice, name,
			"Remember the code word: zebra-41. Then count from 1 to 30, one number per line.", "")
		if got.status != http.StatusOK || got.failure != "" || got.conversation == "" || !strings.Contains(got.text, "30") {
			t.Fatalf("status %d, failure %q: %s", got.status, got.failure, got.raw)
		}

		conversation = got.conversation
		t.Logf("%d text events, first after %s, done after %s, stop reason %q",
			got.pieces, got.firstText.Round(time.Millisecond), got.total.Round(time.Millisecond), got.stopReason)

		if got.pieces < 2 {
			t.Errorf("the answer arrived in %d piece(s); it should be streamed", got.pieces)
		}
	})

	t.Run("a second turn remembers the first", func(t *testing.T) {
		got := invokeAgent(t, base, alice, name, "What was the code word? Answer with the code word only.", conversation)
		if got.status != http.StatusOK || got.failure != "" || !strings.Contains(got.text, "zebra-41") {
			t.Errorf("status %d, failure %q, text %q", got.status, got.failure, got.text)
		}

		if got.conversation != conversation {
			t.Errorf("the conversation handle changed: %q", got.conversation)
		}
	})

	t.Run("a handle agentbox did not issue to the caller is 404", func(t *testing.T) {
		got := invokeAgent(t, base, alice, name, "hi", strings.Repeat("0", 32))
		if got.status != http.StatusNotFound {
			t.Errorf("status %d: %s", got.status, got.raw)
		}
	})

	t.Run("another principal's handle is 404", func(t *testing.T) {
		if bob == "" {
			t.Skipf("set %s", envOtherTokenCmd)
		}

		got := invokeAgent(t, base, bob, name, "What was the code word?", conversation)
		if got.status != http.StatusNotFound || strings.Contains(got.raw, "zebra") {
			t.Errorf("status %d: %s", got.status, got.raw)
		}
	})

	t.Run("a second turn while one is running is a conflict", func(t *testing.T) {
		first := make(chan invocation, 1)

		go func() {
			first <- invokeAgent(t, base, alice, name, "Count from 1 to 400, one number per line.", conversation)
		}()

		// The first turn holds the conversation as soon as it is accepted.
		time.Sleep(1500 * time.Millisecond)

		second := invokeAgent(t, base, alice, name, "Say hi.", conversation)
		if second.status != http.StatusConflict {
			t.Errorf("status %d: %s", second.status, second.raw)
		}

		if got := <-first; got.status != http.StatusOK || got.failure != "" {
			t.Errorf("the running turn: status %d, failure %q", got.status, got.failure)
		}
	})

	t.Run("MCP: agent_invoke", func(t *testing.T) {
		session := mcpSession(t, base, alice)

		if names := toolNames(t, session); !names["agent_invoke"] || !names["agent_list"] {
			t.Fatalf("tools: %v", names)
		}

		res, err := session.CallTool(context.Background(), &sdk.CallToolParams{
			Name:      "agent_invoke",
			Arguments: map[string]any{"agent": name, "message": "Reply with the single word: pong"},
		})
		if err != nil || res.IsError {
			t.Fatalf("agent_invoke: %v %+v", err, res)
		}

		raw, _ := json.Marshal(res)
		if !strings.Contains(strings.ToLower(string(raw)), "pong") {
			t.Errorf("agent_invoke: %s", raw)
		}
	})

	t.Run("a token without agent:use is 403", func(t *testing.T) {
		if target.noScope == "" {
			t.Skipf("set %s", envNoScopeTokenCmd)
		}

		got := invokeAgent(t, base, target.noScope, name, "hi", "")
		if got.status != http.StatusForbidden {
			t.Errorf("status %d: %s", got.status, got.raw)
		}
	})

	t.Run("an agent no policy permits is 403, an unknown one 404", func(t *testing.T) {
		if !target.deployed {
			if got := invokeAgent(t, base, alice, "locked", "hi", ""); got.status != http.StatusForbidden {
				t.Errorf("locked: status %d: %s", got.status, got.raw)
			}
		}

		if got := invokeAgent(t, base, alice, "no-such-agent", "hi", ""); got.status != http.StatusNotFound {
			t.Errorf("unknown: status %d: %s", got.status, got.raw)
		}
	})

	t.Run("A2A: the card is public, message/send and tasks/get", func(t *testing.T) {
		card := call(t, http.MethodGet, base+"/a2a/agents/"+name, "", "")
		if card.status != http.StatusOK || !strings.Contains(string(card.body), `"protocolVersion"`) {
			t.Fatalf("card: status %d: %s", card.status, card.body)
		}

		message := map[string]any{
			"role": "user", "kind": "message", "messageId": "m1",
			"parts": []any{map[string]any{"kind": "text", "text": "Reply with the single word: pong"}},
		}

		status, msg := a2aCall(t, base, alice, name, "message/send", map[string]any{"message": message})

		task, _ := msg["result"].(map[string]any)
		state, _ := task["status"].(map[string]any)

		if status != http.StatusOK || state["state"] != "completed" ||
			!strings.Contains(strings.ToLower(fmt.Sprint(task["artifacts"])), "pong") {
			t.Fatalf("message/send: status %d: %v", status, msg)
		}

		id, _ := task["id"].(string)

		status, msg = a2aCall(t, base, alice, name, "tasks/get", map[string]any{"id": id})
		if got, _ := msg["result"].(map[string]any); status != http.StatusOK || got["id"] != id {
			t.Errorf("tasks/get: status %d: %v", status, msg)
		}

		// A task belongs to the principal that started it.
		if bob != "" {
			_, msg = a2aCall(t, base, bob, name, "tasks/get", map[string]any{"id": id})
			if msg["error"] == nil {
				t.Errorf("tasks/get by another principal: %v", msg)
			}
		}

		if r := call(t, http.MethodPost, base+"/a2a/agents/"+name, "", `{}`); r.status != http.StatusUnauthorized {
			t.Errorf("A2A without a token: status %d", r.status)
		}
	})
}
