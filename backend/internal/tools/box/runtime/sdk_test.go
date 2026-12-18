package runtime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// fakeAWS is the AgentCore data plane as the SDK sees it.
type fakeAWS struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	// status answers every request when it is not 0.
	status int
	// events is the body of a command answer.
	events []byte
}

func newFakeAWS(t *testing.T) *fakeAWS {
	t.Helper()

	f := &fakeAWS{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		f.mu.Lock()
		f.requests = append(f.requests, r)
		f.bodies = append(f.bodies, string(body))
		status, events := f.status, f.events
		f.mu.Unlock()

		w.Header().Set("X-Amzn-Requestid", "req-123")

		if status != 0 {
			w.Header().Set("X-Amzn-Errortype", "ResourceNotFoundException")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"session not found"}`))

			return
		}

		switch {
		case strings.HasSuffix(r.URL.Path, "/invocations"):
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Amzn-Bedrock-AgentCore-Runtime-Session-Endpoint-Url", testEndpoint)
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		case strings.HasSuffix(r.URL.Path, "/commands"):
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			_, _ = w.Write(events)
		case strings.HasSuffix(r.URL.Path, "/stopruntimesession"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)

	return f
}

func (f *fakeAWS) last() (*http.Request, string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.requests[len(f.requests)-1], f.bodies[len(f.bodies)-1]
}

// chunk encodes one event of the command stream.
func chunk(t *testing.T, payload string) []byte {
	t.Helper()

	var buf strings.Builder

	err := eventstream.NewEncoder().Encode(&buf, eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":message-type", Value: eventstream.StringValue("event")},
			{Name: ":event-type", Value: eventstream.StringValue("chunk")},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
		},
		Payload: []byte(payload),
	})
	if err != nil {
		t.Fatal(err)
	}

	return []byte(buf.String())
}

// sdkBackend is a backend whose AgentCore client is the real SDK client,
// pointed at the fake.
func sdkBackend(t *testing.T, f *fakeAWS, mutate func(*config.Environment)) (*Backend, box.Session, *coretest.Relay) {
	t.Helper()

	relay := &coretest.Relay{}

	b, _ := New(relay).(*Backend)
	b.endpoint = f.server.URL

	env := testEnv("")
	if mutate != nil {
		mutate(env)
	}

	s := testSession(env)
	b.Prepare(env, s.Record)

	return b, s, relay
}

func TestSDKInvokeIsSignedForTheSession(t *testing.T) {
	t.Parallel()

	f := newFakeAWS(t)
	b, s, _ := sdkBackend(t, f, nil)

	ac, err := b.agentCore(t.Context(), s, b)
	if err != nil {
		t.Fatal(err)
	}

	tgt, _ := targetOf(s)

	ctx, trace := box.WithCallTrace(t.Context())

	endpoint, _, err := ac.invoke(ctx, tgt, initPayload(tgt))
	if err != nil {
		t.Fatal(err)
	}

	if endpoint != testEndpoint {
		t.Fatalf("session endpoint %q", endpoint)
	}

	if trace.LastAWSRequestID() != "req-123" {
		t.Fatalf("request id %q", trace.LastAWSRequestID())
	}

	r, body := f.last()

	if r.URL.Path != "/runtimes/"+testARN+"/invocations" && r.URL.EscapedPath() != "/runtimes/"+url.PathEscape(testARN)+"/invocations" {
		t.Fatalf("path %q", r.URL.EscapedPath())
	}

	if r.URL.Query().Get("qualifier") != "DEFAULT" || body != string(initPayload(tgt)) || !strings.Contains(body, tgt.sessionID) {
		t.Fatalf("qualifier %q body %q", r.URL.Query().Get("qualifier"), body)
	}

	// The session is the one agentbox generated.
	if got := r.Header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id"); got != s.Record.Downstream[keySessionID] {
		t.Fatalf("session id header %q", got)
	}

	// Signed with the principal's session, for the region of the runtime.
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDTEST/") || !strings.Contains(auth, "/eu-central-1/bedrock-agentcore/") {
		t.Fatalf("Authorization %q", auth)
	}
}

func TestSDKJWTRuntimeUsesARelayToken(t *testing.T) {
	t.Parallel()

	f := newFakeAWS(t)
	b, s, relay := sdkBackend(t, f, func(env *config.Environment) { env.Runtime.Auth = "jwt" })

	if err := b.Stop(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	r, _ := f.last()

	if got := r.Header.Get("Authorization"); got != "Bearer relay."+testARN+"."+s.Principal.OwnerKey {
		t.Fatalf("Authorization %q", got)
	}

	if r.Header.Get("X-Amz-Security-Token") != "" || r.Header.Get("X-Amz-Date") != "" {
		t.Fatalf("a JWT runtime request carries AWS credentials: %v", r.Header)
	}

	if len(relay.Hops) != 1 || relay.Hops[0].Audience != testARN {
		t.Fatalf("hops %+v", relay.Hops)
	}

	// A background step has no principal to mint a token for, and a JWT
	// runtime refuses SigV4 (measured, architecture §12 item 25): the stop
	// fails without a call, and the reaper keeps the record until the
	// session has ended by itself.
	s.Principal = nil
	sent := len(f.requests)

	if err := b.Stop(t.Context(), s); err == nil {
		t.Fatal("a background stop of a JWT runtime session reported success")
	}

	if len(f.requests) != sent {
		t.Fatal("a background stop of a JWT runtime session called AWS")
	}

	// An expired principal mints nothing and calls nothing.
	s.Principal = coretest.Principal("a")
	s.Principal.ExpiresAt = time.Now().Add(-time.Second)

	if err := b.Stop(t.Context(), s); !core.IsCode(err, core.CodeUnauthenticated) {
		t.Fatalf("expired principal: %v", err)
	}

	if len(f.requests) != sent {
		t.Fatal("a call was made for an expired principal")
	}
}

func TestSDKStop(t *testing.T) {
	t.Parallel()

	f := newFakeAWS(t)
	b, s, _ := sdkBackend(t, f, nil)

	if err := b.Stop(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	r, body := f.last()
	id := s.Record.Downstream[keySessionID]

	if !strings.HasSuffix(r.URL.Path, "/stopruntimesession") || r.Header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id") != id ||
		!strings.Contains(body, `"stop-`+id+`"`) {
		t.Fatalf("stop request %s %q", r.URL.Path, body)
	}

	// A session that is already gone is not an error.
	f.status = http.StatusNotFound

	if err := b.Stop(t.Context(), s); err != nil {
		t.Fatalf("Stop of a missing session: %v", err)
	}
}

func TestSDKCommandStream(t *testing.T) {
	t.Parallel()
	requireBash(t)

	f := newFakeAWS(t)
	f.events = append(f.events, chunk(t, `{"contentStart":{}}`)...)
	f.events = append(f.events, chunk(t, `{"contentDelta":{"stdout":"hello "}}`)...)
	f.events = append(f.events, chunk(t, `{"contentDelta":{"stdout":"world\n","stderr":"warn\n"}}`)...)
	f.events = append(f.events, chunk(t, `{"contentStop":{"exitCode":2,"status":"COMPLETED"}}`)...)

	b, s, _ := sdkBackend(t, f, nil)

	var events []box.Event

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "make", Timeout: 10 * time.Minute}, collect(&events))
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, exit := outputOf(events)
	if stdout != "hello world\n" || stderr != "warn\n" || exit == nil || exit.Code != 2 || exit.Error != "" {
		t.Fatalf("stdout %q stderr %q exit %+v", stdout, stderr, exit)
	}

	r, body := f.last()
	if !strings.HasSuffix(r.URL.Path, "/commands") || !strings.Contains(body, `"timeout":600`) ||
		!strings.Contains(body, `"command":"/bin/bash -c \"echo `) {
		t.Fatalf("command request %s %q", r.URL.Path, body)
	}

	// TIMED_OUT is reported as the exit's error.
	f.events = append(chunk(t, `{"contentDelta":{"stdout":"x"}}`), chunk(t, `{"contentStop":{"exitCode":-1,"status":"TIMED_OUT"}}`)...)
	events = nil

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "sleep 1000"}, collect(&events))
	if _, _, exit = outputOf(events); err != nil || exit == nil || exit.Code != -1 || exit.Error != "timed out" {
		t.Fatalf("timed out: %v %+v", err, events)
	}

	// A stream without an exit is an unknown result, sent once.
	f.events = chunk(t, `{"contentDelta":{"stdout":"partial"}}`)
	sent := len(f.requests)

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "deploy"}, func(box.Event) {})
	if !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("cut stream: %v", err)
	}

	if len(f.requests) != sent+1 {
		t.Fatalf("the command was sent %d times", len(f.requests)-sent)
	}

	// A server error is not retried either.
	f.status = http.StatusInternalServerError
	sent = len(f.requests)

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "deploy"}, func(box.Event) {})
	if err == nil || len(f.requests) != sent+1 {
		t.Fatalf("server error: %v, sent %d times", err, len(f.requests)-sent)
	}
}
