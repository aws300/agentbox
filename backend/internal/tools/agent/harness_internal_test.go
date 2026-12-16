package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

// harnessServer is a local stand-in for the AgentCore data plane endpoint: it
// records the request and answers with an event stream.
type harnessServer struct {
	*httptest.Server

	request *http.Request
	body    string
}

func newHarnessServer(t *testing.T, events ...[2]string) *harnessServer {
	t.Helper()

	h := &harnessServer{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		h.request = r.Clone(context.Background())
		h.body = string(raw)

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.Header().Set("X-Amzn-Requestid", "req-123")
		w.WriteHeader(http.StatusOK)

		enc := eventstream.NewEncoder()

		for _, ev := range events {
			msg := eventstream.Message{Payload: []byte(ev[1])}
			msg.Headers.Set(":message-type", eventstream.StringValue("event"))
			msg.Headers.Set(":event-type", eventstream.StringValue(ev[0]))
			msg.Headers.Set(":content-type", eventstream.StringValue("application/json"))

			err := enc.Encode(w, msg)
			if err != nil {
				t.Errorf("encode: %v", err)
			}
		}
	}))
	t.Cleanup(h.Close)

	return h
}

var answer = [][2]string{
	{"messageStart", `{"role":"assistant"}`},
	{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"Hel"}}`},
	{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"lo"}}`},
	{"contentBlockStop", `{"contentBlockIndex":0}`},
	{"messageStop", `{"stopReason":"end_turn"}`},
}

func collect(t *testing.T, h Harness, req HarnessRequest) (text, stop, requestID string) {
	t.Helper()

	var b strings.Builder

	requestID, err := h.Invoke(context.Background(), req, func(ev HarnessEvent) {
		b.WriteString(ev.Text)

		if ev.StopReason != "" {
			stop = ev.StopReason
		}
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}

	return b.String(), stop, requestID
}

const testARN = "arn:aws:bedrock-agentcore:us-west-2:111122223333:harness/Helper-abcdefghij"

// A JWT-authorized harness gets the relay token as a bearer credential and no
// SigV4 signature, on the documented path, with the session id in its header
// and the actor id in the body.
func TestSDKHarnessSendsBearerInsteadOfSigV4(t *testing.T) {
	t.Parallel()

	srv := newHarnessServer(t, answer...)
	h := &sdkHarness{region: "us-west-2", endpoint: srv.URL}

	text, stop, rid := collect(t, h, HarnessRequest{
		ARN:         testARN,
		SessionID:   strings.Repeat("s", 40),
		ActorID:     "actor-1",
		Message:     "hi",
		BearerToken: "relay-token",
	})

	if text != "Hello" || stop != "end_turn" || rid != "req-123" {
		t.Fatalf("text = %q, stop = %q, request id = %q", text, stop, rid)
	}

	r := srv.request
	if got := r.Header.Get("Authorization"); got != "Bearer relay-token" {
		t.Fatalf("Authorization = %q, want the bearer relay token", got)
	}

	for _, name := range []string{"X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256"} {
		if r.Header.Get(name) != "" {
			t.Errorf("SigV4 header %s was sent with a bearer token", name)
		}
	}

	if r.Method != http.MethodPost || r.URL.Path != "/harnesses/invoke" || r.URL.Query().Get("harnessArn") != testARN {
		t.Fatalf("request = %s %s", r.Method, r.URL)
	}

	if got := r.Header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id"); got != strings.Repeat("s", 40) {
		t.Errorf("session header = %q", got)
	}

	// The unverified end-user header is never used (architecture §5.9).
	if r.Header.Get("X-Amzn-Bedrock-AgentCore-Runtime-User-Id") != "" {
		t.Error("the runtime user id header was sent")
	}

	if !strings.Contains(srv.body, `"actorId":"actor-1"`) || !strings.Contains(srv.body, `"text":"hi"`) {
		t.Fatalf("body = %s", srv.body)
	}
}

// The stop of a JWT-authorized harness's session is StopRuntimeSession with
// the harness ARN, the relay token and no SigV4 signature.
func TestSDKHarnessStopsTheSessionWithTheBearer(t *testing.T) {
	t.Parallel()

	var got *http.Request

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Requestid", "req-stop")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	h := &sdkHarness{region: "us-west-2", endpoint: srv.URL}
	session := strings.Repeat("s", 40)

	rid, err := h.Stop(context.Background(), HarnessRequest{ARN: testARN, SessionID: session, BearerToken: "relay-token"})
	if err != nil || rid != "req-stop" {
		t.Fatalf("Stop = %q, %v", rid, err)
	}

	if got.Method != http.MethodPost || !strings.HasSuffix(got.URL.Path, "/stopruntimesession") ||
		!strings.Contains(got.URL.Path, "harness") {
		t.Fatalf("request = %s %s", got.Method, got.URL)
	}

	if auth := got.Header.Get("Authorization"); auth != "Bearer relay-token" {
		t.Fatalf("Authorization = %q, want the bearer relay token", auth)
	}

	if got.Header.Get("X-Amz-Date") != "" || got.Header.Get("X-Amz-Security-Token") != "" {
		t.Error("a SigV4 header was sent with a bearer token")
	}

	if sid := got.Header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id"); sid != session {
		t.Errorf("session header = %q", sid)
	}
}

// A session that is already gone is a successful stop.
func TestSDKHarnessStopOfAMissingSessionSucceeds(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Errortype", "ResourceNotFoundException")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Session not found or has been terminated"}`))
	}))
	t.Cleanup(srv.Close)

	h := &sdkHarness{region: "us-west-2", endpoint: srv.URL}

	_, err := h.Stop(context.Background(), HarnessRequest{
		ARN: testARN, SessionID: strings.Repeat("s", 40), BearerToken: "relay-token",
	})
	if err != nil {
		t.Fatalf("Stop of a missing session: %v", err)
	}
}

// An IAM harness is called with the principal's role session and SigV4.
func TestSDKHarnessSignsWithTheSessionForIAM(t *testing.T) {
	t.Parallel()

	srv := newHarnessServer(t, answer...)
	h := &sdkHarness{region: "us-west-2", endpoint: srv.URL}

	cfg := aws.Config{
		Region:      "us-west-2",
		Credentials: credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", "session-token"),
	}

	text, _, _ := collect(t, h, HarnessRequest{
		ARN: testARN, SessionID: strings.Repeat("s", 40), ActorID: "actor-1", Message: "hi", AWS: &cfg,
	})
	if text != "Hello" {
		t.Fatalf("text = %q", text)
	}

	auth := srv.request.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") {
		t.Fatalf("Authorization = %q, want SigV4", auth)
	}
}

// stubHarness answers with fixed events.
type stubHarness struct {
	events []HarnessEvent
	err    error
}

func (stubHarness) Stop(context.Context, HarnessRequest) (string, error) { return "", nil }

func (s stubHarness) Invoke(_ context.Context, _ HarnessRequest, emit func(HarnessEvent)) (string, error) {
	for _, ev := range s.events {
		emit(ev)
	}

	return "", s.err
}
