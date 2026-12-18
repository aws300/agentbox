package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// recorder notes the JSON-RPC methods and HTTP methods a client sent.
type recorder struct {
	mu   sync.Mutex
	seen []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.seen = append(r.seen, s)
}

func (r *recorder) has(s string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, x := range r.seen {
		if x == s {
			return true
		}
	}

	return false
}

// serve runs the handler behind what the integrator's token middleware does:
// it puts a verified principal in the context.
func serve(t *testing.T, h http.Handler, p *core.Principal) (*httptest.Server, *recorder) {
	t.Helper()

	rec := &recorder{}
	mux := http.NewServeMux()
	mux.Handle("/mcp", h)
	mux.Handle("/mcp/boxes/{box_id}", h)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Method)

		if m := r.Header.Get(headerMethod); m != "" {
			rec.add(m)
		}

		if r.Header.Get("Mcp-Session-Id") != "" {
			rec.add("session")
		}

		mux.ServeHTTP(w, r.WithContext(core.WithPrincipal(r.Context(), p)))
	}))
	t.Cleanup(srv.Close)

	return srv, rec
}

func sdkTools() core.ToolProvider {
	return providerFunc(func(_ context.Context, p *core.Principal, bind core.Binding) []core.Tool {
		search := tool("web_search", func(_ context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var in struct {
				Q string `json:"q"`
			}

			err := json.Unmarshal(args, &in)
			if err != nil {
				return nil, core.Invalid("q must be a string")
			}

			return &core.ToolResult{
				Text: "result for " + in.Q, Structured: map[string]any{"query": in.Q}, Untrusted: true,
			}, nil
		})
		search.ReadOnly = true

		out := []core.Tool{search, staticTool("box_stop", nil, core.NotFound("box"))}
		if bind.BoxID == "" && p.HasScope(core.ScopeBoxUse) {
			out = append(out, staticTool("box_create", &core.ToolResult{Text: "created"}, nil))
		}

		return out
	})
}

// roundTrip connects the go-sdk client to the handler and runs
// connect → tools/list → tools/call.
func roundTrip(t *testing.T, endpoint, wantVersion string, wantTools string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := sdk.NewClient(&sdk.Implementation{Name: "agentbox-test", Version: "1"}, nil)

	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: endpoint}, nil)
	if err != nil {
		t.Fatalf("the go-sdk client could not connect: %v", err)
	}

	defer func() { _ = session.Close() }()

	init := session.InitializeResult()
	if init == nil || init.ProtocolVersion != wantVersion {
		t.Fatalf("negotiated %+v, want protocol version %s", init, wantVersion)
	}

	if init.Capabilities == nil || init.Capabilities.Tools == nil {
		t.Errorf("the server did not announce tools: %+v", init.Capabilities)
	}

	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	names := make([]string, 0, len(list.Tools))
	for _, tl := range list.Tools {
		names = append(names, tl.Name)

		if tl.Name == "web_search" && (tl.Annotations == nil || !tl.Annotations.ReadOnlyHint || tl.Title == "") {
			t.Errorf("web_search as the client decoded it: %+v", tl)
		}
	}

	if got := strings.Join(names, ","); got != wantTools {
		t.Errorf("tools: %s, want %s", got, wantTools)
	}

	res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "web_search", Arguments: map[string]any{"q": "cedar"}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	text, ok := res.Content[0].(*sdk.TextContent)
	if !ok || res.IsError || !strings.Contains(text.Text, "result for cedar") ||
		!strings.HasPrefix(text.Text, untrustedNotice) {
		t.Errorf("web_search result: %+v", res)
	}

	structured, _ := json.Marshal(res.StructuredContent)
	if string(structured) != `{"query":"cedar"}` {
		t.Errorf("structured content: %s", structured)
	}

	// A capability error reaches the client as a tool result a model can read.
	res, err = session.CallTool(ctx, &sdk.CallToolParams{Name: "box_stop", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool box_stop: %v", err)
	}

	if text, ok := res.Content[0].(*sdk.TextContent); !ok || !res.IsError || !strings.Contains(text.Text, "not_found") {
		t.Errorf("box_stop result: %+v", res)
	}

	_, err = session.CallTool(ctx, &sdk.CallToolParams{Name: "no_such_tool", Arguments: map[string]any{}})
	if err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Errorf("unknown tool: %v", err)
	}
}

// TestSDKClientDefaultVersion proves the wire agreement that matters: the
// go-sdk client, as shipped, negotiates 2026-07-28 with this handler through
// server/discover, without a handshake and without a session.
func TestSDKClientDefaultVersion(t *testing.T) {
	t.Parallel()

	srv, rec := serve(t, newTestHandler(testConfig(), sdkTools()), coretest.Principal("a"))

	roundTrip(t, srv.URL+"/mcp", "2026-07-28", "box_create,box_stop,web_search")
	roundTrip(t, srv.URL+"/mcp/boxes/box-1", "2026-07-28", "box_stop,web_search")

	if !rec.has(methodDiscover) || rec.has("session") {
		t.Errorf("want server/discover and no session id, client sent %v", rec.seen)
	}
}

// TestSDKClientOlderVersion is the compatibility path of architecture §12
// item 12: an operator lists an older version and a client falls back to the
// initialize handshake against the same stateless handler.
func TestSDKClientOlderVersion(t *testing.T) {
	t.Parallel()

	srv, rec := serve(t, newTestHandler(testConfig("2025-11-25"), sdkTools()), coretest.Principal("a"))

	roundTrip(t, srv.URL+"/mcp", "2025-11-25", "box_create,box_stop,web_search")

	if rec.has("session") {
		t.Errorf("the client was given a session id: %v", rec.seen)
	}
}

// TestSDKClientPinnedToOlderVersionIsRefused: with the default configuration a
// client that only speaks an older revision cannot connect.
func TestSDKClientPinnedToOlderVersionIsRefused(t *testing.T) {
	t.Parallel()

	srv, _ := serve(t, newTestHandler(testConfig(), sdkTools()), coretest.Principal("a"))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := sdk.NewClient(&sdk.Implementation{Name: "old-client", Version: "1"}, nil)

	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: srv.URL + "/mcp"},
		&sdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err == nil {
		_ = session.Close()

		t.Fatal("a 2025-11-25 client connected to a server that accepts 2026-07-28 only")
	}
}

// TestSDKClientImageContent: a result with a picture (a desktop screenshot)
// reaches the go-sdk client as a text block and an image block, labelled as
// outside data, and an image block carries no text.
func TestSDKClientImageContent(t *testing.T) {
	t.Parallel()

	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3}
	tools := providerFunc(func(context.Context, *core.Principal, core.Binding) []core.Tool {
		return []core.Tool{
			staticTool("desktop_screenshot", &core.ToolResult{
				Text:       "Screenshot of the desktop, 1280 x 800 pixels.",
				Structured: map[string]any{"width": 1280, "height": 800},
				Images:     []core.Image{{MediaType: "image/png", Data: png}},
			}, nil),
			staticTool("bad_image", &core.ToolResult{Text: "x", Images: []core.Image{{MediaType: "text/html", Data: png}}}, nil),
		}
	})

	h := newTestHandler(testConfig(), tools)
	srv, _ := serve(t, h, coretest.Principal("a"))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := sdk.NewClient(&sdk.Implementation{Name: "agentbox-test", Version: "1"}, nil)

	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("the go-sdk client could not connect: %v", err)
	}

	defer func() { _ = session.Close() }()

	res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "desktop_screenshot", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	if len(res.Content) != 2 || res.IsError {
		t.Fatalf("content: %+v", res)
	}

	text, ok := res.Content[0].(*sdk.TextContent)
	if !ok || text.Text != "Screenshot of the desktop, 1280 x 800 pixels." {
		t.Errorf("first block: %+v", res.Content[0])
	}

	img, ok := res.Content[1].(*sdk.ImageContent)
	if !ok || img.MIMEType != "image/png" || string(img.Data) != string(png) {
		t.Errorf("second block: %+v", res.Content[1])
	}

	if res.Meta[metaUntrusted] != true {
		t.Errorf("a result with a picture is not labelled as outside data: %v", res.Meta)
	}

	// The wire form of an image block has no text member.
	r := callShot(coretest.Principal("a"), "desktop_screenshot").do(t, h)
	if !strings.Contains(string(r.Raw), `{"type":"image","data":"iVBORw0KGgoBAgM=","mimeType":"image/png"}`) {
		t.Errorf("wire form: %s", r.Raw)
	}

	// Something that is not a picture is not sent as one.
	if r := callShot(coretest.Principal("a"), "bad_image").do(t, h); strings.Contains(string(r.Raw), "text/html") {
		t.Errorf("a non-image was sent as an image: %s", r.Raw)
	}
}
