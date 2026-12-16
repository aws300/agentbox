package agentbox_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentbox "github.com/aws300/agentbox/sdk/go"
)

const testToken = "eyJhbGciOiJSUzI1NiJ9.test-token.sig"

// fake is a minimal Connect server: handlers keyed by "Service/Method".
type fake struct {
	t        *testing.T
	calls    atomic.Int32
	handlers map[string]http.HandlerFunc
}

func newFake(t *testing.T, handlers map[string]http.HandlerFunc) (*fake, *agentbox.Client) {
	t.Helper()

	f := &fake{t: t, handlers: handlers}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c, err := agentbox.New(srv.URL, agentbox.StaticToken(testToken), agentbox.WithCreateRetries(2))
	if err != nil {
		t.Fatal(err)
	}

	return f, c
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)

	if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
		w.WriteHeader(http.StatusUnauthorized)

		return
	}

	if r.Method != http.MethodPost || r.Header.Get("Connect-Protocol-Version") != "1" {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}

	h, ok := f.handlers[strings.TrimPrefix(r.URL.Path, "/agentbox.v1.")]
	if !ok {
		f.t.Errorf("unexpected path %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)

		return
	}

	h(w, r)
}

func readJSON(t *testing.T, r *http.Request) map[string]any {
	t.Helper()

	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type %q", ct)
	}

	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}

	return m
}

// readEnvelope reads the single request message of a server-streaming call.
func readEnvelope(t *testing.T, r *http.Request) map[string]any {
	t.Helper()

	if ct := r.Header.Get("Content-Type"); ct != "application/connect+json" {
		t.Errorf("content type %q", ct)
	}

	b, _ := io.ReadAll(r.Body)
	if len(b) < 5 || b[0] != 0 || int(binary.BigEndian.Uint32(b[1:5])) != len(b)-5 {
		t.Fatalf("bad envelope % x", b)
	}

	var m map[string]any
	if err := json.Unmarshal(b[5:], &m); err != nil {
		t.Fatal(err)
	}

	return m
}

func frame(flags byte, v any) []byte {
	b, _ := json.Marshal(v)
	out := make([]byte, 5, 5+len(b))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:], uint32(len(b)))

	return append(out, b...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var boxJSON = map[string]any{
	"boxId": "bx_1", "name": "demo", "environment": "code", "state": "BOX_STATE_READY",
	"createTime": "2026-12-16T10:00:00Z", "idleTimeout": "900s",
	"capabilities": map[string]any{"executeCode": true, "files": true},
}

func TestCreateBox(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/CreateBox": func(w http.ResponseWriter, r *http.Request) {
			m := readJSON(t, r)
			if m["environment"] != "code" || m["name"] != "demo" || m["idleTimeout"] != "300s" {
				t.Errorf("request %v", m)
			}

			writeJSON(w, http.StatusOK, map[string]any{"box": boxJSON})
		},
	})

	b, err := c.CreateBox(context.Background(), agentbox.CreateBoxRequest{
		Environment: "code", Name: "demo", IdleTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	if b.ID != "bx_1" || b.State != agentbox.StateReady || time.Duration(b.IdleTimeout) != 15*time.Minute ||
		!b.Capabilities.ExecuteCode || b.CreateTime.IsZero() {
		t.Errorf("box %+v", b)
	}
}

func TestErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		status   int
		header   map[string]string
		body     any
		sentinel error
		retry    time.Duration
	}{
		{"connect not found", 404, nil, map[string]any{"code": "not_found", "message": "box not found"}, agentbox.ErrNotFound, 0},
		{"numeric code", 401, nil, map[string]any{"code": 16, "message": "invalid token"}, agentbox.ErrUnauthenticated, 0},
		{"plain 403", 403, nil, "denied", agentbox.ErrPermissionDenied, 0},
		{"conflict", 409, nil, map[string]any{"code": "already_exists"}, agentbox.ErrAlreadyExists, 0},
		{"quota", 429, map[string]string{"Retry-After": "7"}, map[string]any{"code": "resource_exhausted"}, agentbox.ErrResourceExhausted, 7 * time.Second},
		{"unavailable", 503, map[string]string{"Retry-After": "2"}, nil, agentbox.ErrUnavailable, 2 * time.Second},
		{"unimplemented", 501, nil, nil, agentbox.ErrUnimplemented, 0},
		{"precondition over 400", 400, nil, map[string]any{"code": "failed_precondition"}, agentbox.ErrFailedPrecondition, 0},
		{"unsupported over 422", 422, nil, nil, agentbox.ErrFailedPrecondition, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, c := newFake(t, map[string]http.HandlerFunc{
				"BoxService/GetBox": func(w http.ResponseWriter, _ *http.Request) {
					for k, v := range tc.header {
						w.Header().Set(k, v)
					}

					writeJSON(w, tc.status, tc.body)
				},
			})

			_, err := c.GetBox(context.Background(), "bx_1")
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("got %v, want %v", err, tc.sentinel)
			}

			var e *agentbox.Error
			if !errors.As(err, &e) || e.HTTPStatus != tc.status || e.RetryAfter != tc.retry {
				t.Errorf("error %+v", e)
			}

			if strings.Contains(err.Error(), testToken) {
				t.Error("the token leaked into an error")
			}
		})
	}
}

func TestNamedCreateRetriedOnUnavailable(t *testing.T) {
	t.Parallel()

	var n atomic.Int32

	f, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/CreateBox": func(w http.ResponseWriter, _ *http.Request) {
			if n.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				writeJSON(w, 503, map[string]any{"code": "unavailable"})

				return
			}

			writeJSON(w, 200, map[string]any{"box": boxJSON})
		},
	})

	if _, err := c.CreateBox(context.Background(), agentbox.CreateBoxRequest{Environment: "code", Name: "demo"}); err != nil {
		t.Fatal(err)
	}

	if f.calls.Load() != 2 {
		t.Errorf("calls %d", f.calls.Load())
	}
}

func TestUnnamedCreateNotRetried(t *testing.T) {
	t.Parallel()

	f, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/CreateBox": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 503, map[string]any{"code": "unavailable"})
		},
	})

	_, err := c.CreateBox(context.Background(), agentbox.CreateBoxRequest{Environment: "code"})
	if !errors.Is(err, agentbox.ErrUnavailable) || f.calls.Load() != 1 {
		t.Fatalf("err %v, calls %d", err, f.calls.Load())
	}
}

func TestExecuteCode(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/ExecuteCode": func(w http.ResponseWriter, r *http.Request) {
			m := readEnvelope(t, r)
			if m["boxId"] != "bx_1" || m["language"] != "LANGUAGE_PYTHON" || m["code"] != "print(1)" {
				t.Errorf("request %v", m)
			}

			w.Header().Set("Content-Type", "application/connect+json")
			_, _ = w.Write(frame(0, map[string]any{"event": map[string]any{"stdout": "1\n"}}))
			_, _ = w.Write(frame(0, map[string]any{"event": map[string]any{"stderr": "warn"}}))
			_, _ = w.Write(frame(0, map[string]any{"event": map[string]any{"exit": map[string]any{"exitCode": 3, "duration": "0.25s"}}}))
			_, _ = w.Write(frame(2, map[string]any{}))
		},
	})

	s, err := c.ExecuteCode(context.Background(), "bx_1", agentbox.ExecuteCodeRequest{Language: agentbox.Python, Code: "print(1)"})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.Collect()
	if err != nil {
		t.Fatal(err)
	}

	if res.Stdout != "1\n" || res.Stderr != "warn" || res.ExitCode != 3 || res.Duration != 250*time.Millisecond {
		t.Errorf("result %+v", res)
	}
}

func TestStreamEndError(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/ExecuteCommand": func(w http.ResponseWriter, r *http.Request) {
			m := readEnvelope(t, r)
			if m["timeout"] != "60s" {
				t.Errorf("request %v", m)
			}

			_, _ = w.Write(frame(0, map[string]any{"event": map[string]any{"stdout": "partial"}}))
			_, _ = w.Write(frame(2, map[string]any{
				"error":    map[string]any{"code": "resource_exhausted", "message": "quota"},
				"metadata": map[string][]string{"Retry-After": {"4"}},
			}))
		},
	})

	s, err := c.ExecuteCommand(context.Background(), "bx_1", agentbox.ExecuteCommandRequest{Command: "ls", Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.Collect()

	var e *agentbox.Error
	if !errors.As(err, &e) || e.Code != agentbox.CodeResourceExhausted || e.RetryAfter != 4*time.Second {
		t.Fatalf("err %v", err)
	}

	if res.Stdout != "partial" {
		t.Errorf("result %+v", res)
	}
}

func TestBrokenStreamIsNotRetried(t *testing.T) {
	t.Parallel()

	f, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/ExecuteCode": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(frame(0, map[string]any{"event": map[string]any{"stdout": "x"}}))
			// No exit event and no end-of-stream frame: the connection just ends.
		},
	})

	s, err := c.ExecuteCode(context.Background(), "bx_1", agentbox.ExecuteCodeRequest{Language: agentbox.Python, Code: "x"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = s.Collect()

	var e *agentbox.Error
	if !errors.As(err, &e) || e.Code != agentbox.CodeUnknown {
		t.Fatalf("err %v", err)
	}

	if f.calls.Load() != 1 {
		t.Errorf("calls %d", f.calls.Load())
	}
}

func TestStreamRejectedBeforeStart(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/ExecuteCode": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 403, map[string]any{"code": 7, "message": "not permitted"})
		},
	})

	_, err := c.ExecuteCode(context.Background(), "bx_1", agentbox.ExecuteCodeRequest{Language: agentbox.Python, Code: "x"})
	if !errors.Is(err, agentbox.ErrPermissionDenied) {
		t.Fatalf("err %v", err)
	}
}

func TestFiles(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"BoxService/WriteFiles": func(w http.ResponseWriter, r *http.Request) {
			m := readJSON(t, r)
			files, _ := m["files"].([]any)
			if len(files) != 2 {
				t.Fatalf("request %v", m)
			}

			if f0, _ := files[0].(map[string]any); f0["text"] != "hi" || f0["data"] != nil {
				t.Errorf("file 0 %v", f0)
			}

			if f1, _ := files[1].(map[string]any); f1["data"] != "AAEC" || f1["text"] != nil {
				t.Errorf("file 1 %v", f1)
			}

			writeJSON(w, 200, map[string]any{})
		},
		"BoxService/ReadFiles": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"files": []any{
				map[string]any{"path": "a.txt", "text": "hi"},
				map[string]any{"path": "b.bin", "data": "AAEC"},
			}})
		},
		"BoxService/ListFiles": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"files": []any{map[string]any{"path": "a.txt", "size": "2"}}})
		},
		"BoxService/RemoveFiles": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]any{}) },
	})

	ctx := context.Background()
	if err := c.WriteFiles(ctx, "bx_1", []agentbox.File{{Path: "a.txt", Text: "hi"}, {Path: "b.bin", Data: []byte{0, 1, 2}}}); err != nil {
		t.Fatal(err)
	}

	files, err := c.ReadFiles(ctx, "bx_1", []string{"a.txt", "b.bin"})
	if err != nil || files[0].Text != "hi" || string(files[1].Data) != "\x00\x01\x02" {
		t.Fatalf("files %+v, %v", files, err)
	}

	infos, err := c.ListFiles(ctx, "bx_1", "")
	if err != nil || infos[0].Size != 2 {
		t.Fatalf("infos %+v, %v", infos, err)
	}

	if err := c.RemoveFiles(ctx, "bx_1", []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserConnectAndSecretsRedacted(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"BrowserService/ConnectBrowser": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"cdpUrl": "wss://agentbox.example.com/v1/browsers/br_1/cdp"})
		},
		"BrowserService/CreateBrowserTicket": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"cdpUrl": "wss://agentbox.example.com/v1/browsers/br_1/cdp?ticket=SECRET"})
		},
		"BrowserService/RequestLiveView": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"viewPageUrl": "https://agentbox.example.com/view/r1"})
		},
	})

	ctx := context.Background()

	conn, err := c.ConnectBrowser(ctx, "br_1")
	if err != nil {
		t.Fatal(err)
	}

	if conn.Header.Get("Authorization") != "Bearer "+testToken || !strings.HasSuffix(conn.URL, "/cdp") {
		t.Errorf("connection URL %s", conn.URL)
	}

	tk, err := c.CreateBrowserTicket(ctx, "br_1")
	if err != nil || !strings.Contains(tk.URL, "ticket=") {
		t.Fatalf("ticket %v", err)
	}

	for _, s := range []string{fmt.Sprint(conn), fmt.Sprintf("%+v %#v", *conn, conn), fmt.Sprint(tk), fmt.Sprintf("%+v %#v", *tk, tk)} {
		if strings.Contains(s, testToken) || strings.Contains(s, "SECRET") {
			t.Errorf("secret printed: %s", s)
		}
	}

	lv, err := c.RequestLiveView(ctx, "br_1")
	if err != nil || lv.ViewPageURL == "" {
		t.Fatalf("live view %v", err)
	}
}

func TestInvokeAgent(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"AgentService/InvokeAgent": func(w http.ResponseWriter, r *http.Request) {
			if m := readEnvelope(t, r); m["name"] != "researcher" || m["message"] != "hi" {
				t.Errorf("request %v", m)
			}

			_, _ = w.Write(frame(0, map[string]any{"conversation": "cv_1"}))
			_, _ = w.Write(frame(0, map[string]any{"text": "hel"}))
			_, _ = w.Write(frame(0, map[string]any{"text": "lo"}))
			_, _ = w.Write(frame(0, map[string]any{"done": map[string]any{"stopReason": "end_turn"}}))
			_, _ = w.Write(frame(2, map[string]any{}))
		},
	})

	s, err := c.InvokeAgent(context.Background(), "researcher", agentbox.InvokeAgentRequest{Message: "hi"})
	if err != nil {
		t.Fatal(err)
	}

	r, err := s.Collect()
	if err != nil || r.Conversation != "cv_1" || r.Text != "hello" || r.StopReason != "end_turn" {
		t.Fatalf("reply %+v, %v", r, err)
	}
}

func TestSearchAndLists(t *testing.T) {
	t.Parallel()

	_, c := newFake(t, map[string]http.HandlerFunc{
		"SearchService/Search": func(w http.ResponseWriter, r *http.Request) {
			m := readJSON(t, r)
			if m["query"] != "agentcore" || m["maxResults"] != float64(3) || m["publishedAfter"] != "2026-01-01T00:00:00Z" {
				t.Errorf("request %v", m)
			}

			writeJSON(w, 200, map[string]any{"results": []any{map[string]any{"title": "t", "url": "https://example.com"}}})
		},
		"ToolsetService/ListToolsets": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"toolsets": []any{map[string]any{"name": "public", "mcpPath": "/mcp/toolsets/public"}}})
		},
		"AgentService/ListAgents": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{})
		},
		"AgentService/EndConversation": func(w http.ResponseWriter, r *http.Request) {
			var in map[string]string

			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["name"] != "helper" || in["conversation"] != "c0ffee" {
				writeJSON(w, 404, map[string]any{"code": "not_found", "message": "conversation not found"})

				return
			}

			writeJSON(w, 200, map[string]any{"sessionStopped": true})
		},
		"BrowserService/ListBrowsers": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"browsers": []any{map[string]any{"browserId": "br_1", "state": 2, "control": "BROWSER_CONTROL_AGENT"}}})
		},
	})

	ctx := context.Background()

	res, err := c.Search(ctx, agentbox.SearchRequest{Query: "agentcore", MaxResults: 3, PublishedAfter: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil || len(res) != 1 {
		t.Fatalf("search %v %v", res, err)
	}

	ts, err := c.ListToolsets(ctx)
	if err != nil || ts[0].MCPPath != "/mcp/toolsets/public" {
		t.Fatalf("toolsets %v %v", ts, err)
	}

	if a, err := c.ListAgents(ctx); err != nil || len(a) != 0 {
		t.Fatalf("agents %v %v", a, err)
	}

	if stopped, err := c.EndConversation(ctx, "helper", "c0ffee"); err != nil || !stopped {
		t.Fatalf("end conversation %v %v", stopped, err)
	}

	if _, err := c.EndConversation(ctx, "helper", "other"); err == nil {
		t.Fatal("ending an unknown conversation succeeded")
	}

	bs, err := c.ListBrowsers(ctx)
	if err != nil || bs[0].State != agentbox.StateReady || bs[0].Control != agentbox.ControlAgent {
		t.Fatalf("browsers %+v %v", bs, err)
	}
}

func TestTokenProvider(t *testing.T) {
	t.Parallel()

	var fetches atomic.Int32

	p := agentbox.CachedToken(func(context.Context) (string, time.Time, error) {
		fetches.Add(1)

		return testToken, time.Now().Add(5 * time.Minute), nil
	}, 0)
	for range 3 {
		if tok, err := p(context.Background()); err != nil || tok != testToken {
			t.Fatal(err)
		}
	}

	if fetches.Load() != 1 {
		t.Errorf("fetches %d", fetches.Load())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request was sent without a token")
	}))
	t.Cleanup(srv.Close)

	failing := func(context.Context) (string, error) { return "", errors.New("sign in required") }
	c, _ := agentbox.New(srv.URL, failing)

	if _, err := c.ListBoxes(context.Background()); err == nil || !strings.Contains(err.Error(), "sign in required") {
		t.Errorf("err %v", err)
	}

	c, _ = agentbox.New(srv.URL, agentbox.StaticToken("two words"))
	if _, err := c.ListBoxes(context.Background()); err == nil {
		t.Error("a malformed token was sent")
	}
}

func TestBaseURL(t *testing.T) {
	t.Parallel()

	tok := agentbox.StaticToken(testToken)
	for _, u := range []string{"https://agentbox.example.com", "http://localhost:8080", "http://127.0.0.1:1/"} {
		if _, err := agentbox.New(u, tok); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}

	for _, u := range []string{"http://agentbox.example.com", "agentbox.example.com", "https://agentbox.example.com/?x=1"} {
		if _, err := agentbox.New(u, tok); err == nil {
			t.Errorf("%s accepted", u)
		}
	}

	if _, err := agentbox.New("http://agentbox.internal", tok, agentbox.WithInsecureHTTP()); err != nil {
		t.Error(err)
	}
}
