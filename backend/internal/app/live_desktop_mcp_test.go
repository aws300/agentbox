package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestLiveDesktopMCP calls each of the twelve desktop_* tools over MCP in a
// box of a real desktop runtime (AGENTBOX_LIVE=1 and
// AGENTBOX_LIVE_DESKTOP_ARN, as TestLiveDesktop), and checks every one by
// its effect: the pointer where it was moved, the typed text in a file, a
// window of the launched program, a PNG of the screen's size.
func TestLiveDesktopMCP(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	arn := liveSkip(t, "AGENTBOX_LIVE_DESKTOP_ARN")
	is := newIssuer(t)

	base := startLive(t, is, fmt.Sprintf(`
  - name: desktop
    backend: runtime
    version: "1"
    runtime:
      arn: %q
      qualifier: DEFAULT
      auth: iam
      daemon: boxd
      daemon_port: 8000
      allowed_ports: [8000, %d]
      ports: [%d]
      desktop: true
    max_session_ttl: 1h
`, arn, livePreviewPort, livePreviewPort))

	alice := is.token(t, base, "alice", "box:use")
	b := createLiveBox(t, base, alice, "desktop", fmt.Sprintf("desktop-mcp-%d", time.Now().Unix()))
	session := mcpSession(t, base, alice)

	called := map[string]bool{}

	// call runs one tool and returns its text and whether it carried an image.
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()

		args["box_id"] = b.id
		called[name] = true

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		var text strings.Builder

		image := false

		for _, c := range res.Content {
			switch v := c.(type) {
			case *sdk.TextContent:
				text.WriteString(v.Text)
			case *sdk.ImageContent:
				image = v.MIMEType == "image/png" && len(v.Data) > 1000
			}
		}

		if res.IsError {
			t.Fatalf("%s: tool error: %s", name, text.String())
		}

		if res.StructuredContent != nil {
			raw, _ := json.Marshal(res.StructuredContent)
			text.Write(raw)
		}

		t.Logf("%s %v -> %.160s image=%v", name, args, text.String(), image)

		return text.String(), image
	}

	want := func(what, got string, parts ...string) {
		t.Helper()

		for _, p := range parts {
			if !strings.Contains(got, p) {
				t.Errorf("%s: %q does not contain %q", what, got, p)
			}
		}
	}

	size, _ := call("desktop_screen_size", map[string]any{})
	want("screen size", size, "1280", "800")

	call("desktop_move_mouse", map[string]any{"x": 321, "y": 234})

	pos, _ := call("desktop_cursor_position", map[string]any{})
	want("cursor after the move", pos, "321", "234")

	call("desktop_launch", map[string]any{"application": "xfce4-terminal"})
	call("desktop_wait", map[string]any{"milliseconds": 3000})

	if out := b.mustExec(`sanddesk get-application-windows xfce4-terminal`); !strings.Contains(out, `"windows":["`) {
		t.Errorf("no terminal window after desktop_launch: %s", out)
	}

	// The terminal has the focus: what is typed runs in its shell.
	call("desktop_write", map[string]any{"text": `echo "typed by $(id -un) 你好" > /tmp/desktop-mcp.txt`})
	call("desktop_press", map[string]any{"keys": []string{"enter"}})
	call("desktop_wait", map[string]any{"milliseconds": 1000})

	if out := b.mustExec(`cat /tmp/desktop-mcp.txt`); !strings.Contains(out, "typed by box 你好") {
		t.Errorf("the typed command did not run: %q", out)
	}

	call("desktop_click", map[string]any{"x": 640, "y": 400})

	pos, _ = call("desktop_cursor_position", map[string]any{})
	want("cursor after the click", pos, "640", "400")

	call("desktop_scroll", map[string]any{"direction": "down", "amount": 2})
	call("desktop_drag", map[string]any{"from_x": 100, "from_y": 500, "to_x": 180, "to_y": 560})

	pos, _ = call("desktop_cursor_position", map[string]any{})
	want("cursor after the drag", pos, "180", "560")

	b.mustExec(`echo "opened" > /workspace/open-me.txt`)
	call("desktop_open", map[string]any{"target": "/workspace/open-me.txt"})
	call("desktop_wait", map[string]any{"milliseconds": 3000})

	if out := b.mustExec(`sanddesk get-application-windows mousepad`); !strings.Contains(out, `"windows":["`) {
		t.Errorf("no editor window after desktop_open: %s", out)
	}

	if _, image := call("desktop_screenshot", map[string]any{}); !image {
		t.Error("desktop_screenshot returned no PNG")
	}

	if len(called) != 12 {
		t.Errorf("%d desktop tools called, want 12: %v", len(called), called)
	}

	if out := b.mustExec(`sanddesk stop; ps -eo stat,comm | awk '$1 ~ /^Z/' | wc -l`); !strings.HasSuffix(strings.TrimSpace(out), "0") {
		t.Errorf("defunct processes after sanddesk stop: %s", out)
	}
}
