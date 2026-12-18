package box

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

var desktopToolNames = []string{
	ToolDesktopScreenshot, ToolDesktopClick, ToolDesktopMoveMouse, ToolDesktopScroll, ToolDesktopDrag,
	ToolDesktopWrite, ToolDesktopPress, ToolDesktopLaunch, ToolDesktopOpen, ToolDesktopWait,
	ToolDesktopScreenSize, ToolDesktopCursor,
}

// testPNG is a PNG header that says 1280x800; the tools read the size from
// the image and nothing else of it.
func testPNG() []byte {
	png := append([]byte{}, pngSignature...)
	png = append(png, 0, 0, 0, 13, 'I', 'H', 'D', 'R')
	png = binary.BigEndian.AppendUint32(png, 1280)
	png = binary.BigEndian.AppendUint32(png, 800)

	return append(png, 8, 2, 0, 0, 0)
}

// sanddesk is a stand-in for the box: it records the command lines it is
// given and answers what the sanddesk command prints.
type sanddesk struct {
	mu       sync.Mutex
	commands []string
	answer   func(command string, emit func(Event))
}

func (s *sanddesk) run(req CommandRequest, emit func(Event)) {
	s.mu.Lock()
	s.commands = append(s.commands, req.Command)
	answer := s.answer
	s.mu.Unlock()

	if answer != nil {
		answer(req.Command, emit)

		return
	}

	switch {
	case strings.Contains(req.Command, "sanddesk screenshot"):
		emit(Event{Stdout: `{"path":"/tmp/x.png","bytes":29,"width":1,"height":1}` + "\n"})
		emit(Event{Stdout: base64.StdEncoding.EncodeToString(testPNG())})
	case strings.Contains(req.Command, "get-screen-size"):
		emit(Event{Stdout: `{"width":1280,"height":800}` + "\n"})
	case strings.Contains(req.Command, "sanddesk write"):
		emit(Event{Stdout: `{"characters":7}` + "\n"})
	default:
		emit(Event{Stdout: `{"x":640,"y":400}` + "\n"})
	}

	emit(Event{Exit: &Exit{}})
}

func (s *sanddesk) last(t *testing.T) string {
	t.Helper()

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.commands) == 0 {
		t.Fatal("no command reached the box")
	}

	return s.commands[len(s.commands)-1]
}

// desktopFixture adds a desktop environment to the fixture and creates a box
// in it and one in the plain runtime environment.
func desktopFixture(t *testing.T) (*fixture, *sanddesk, *Box, *Box) {
	t.Helper()

	f := newFixture(t)
	f.cfg.Environments = append(f.cfg.Environments, config.Environment{
		Name: "desktop", Backend: config.BackendRuntime, Version: "1",
		Runtime: config.RuntimeEnv{
			ARN: "arn:desk", Daemon: "boxd", DaemonPort: 8000, AllowedPorts: []int{8000, 8081}, Ports: []int{8081},
			Desktop: true,
		},
	})

	sd := &sanddesk{}
	f.rt.command = sd.run

	return f, sd, mustCreate(t, f, "a", CreateRequest{Environment: "desktop"}),
		mustCreate(t, f, "a", CreateRequest{Environment: "tools"})
}

func TestDesktopToolsListed(t *testing.T) {
	t.Parallel()

	// Without a desktop environment no desktop tool exists.
	plain := newFixture(t)
	for _, name := range toolNames(plain.svc.Tools(plain.ctx("a"), plain.principal("a"), core.Binding{})) {
		if strings.HasPrefix(name, "desktop_") {
			t.Fatalf("%s is listed without a desktop environment", name)
		}
	}

	f, _, desk, tools := desktopFixture(t)
	ctx, p := f.ctx("a"), f.principal("a")

	unbound := f.svc.Tools(ctx, p, core.Binding{})
	if got := toolNames(unbound); !slices.Equal(got[len(got)-len(desktopToolNames):], desktopToolNames) {
		t.Fatalf("unbound tools = %v", got)
	}

	bound := f.svc.Tools(ctx, p, core.Binding{BoxID: desk.ID})
	if got := toolNames(bound); !slices.Equal(got[len(got)-len(desktopToolNames):], desktopToolNames) {
		t.Fatalf("tools of a desktop box = %v", got)
	}

	for _, tl := range append(append([]core.Tool{}, unbound...), bound...) {
		if !strings.HasPrefix(tl.Name, "desktop_") {
			continue
		}

		schemaProps(t, tl)

		// No tool speaks of the stream: its address is not a model's.
		text := strings.ToLower(tl.Description + string(tl.InputSchema))
		for _, banned := range []string{"stream", "vnc", "ticket", "8081", "http"} {
			if strings.Contains(text, banned) {
				t.Errorf("%s mentions %q", tl.Name, banned)
			}
		}
	}

	for _, tl := range bound {
		if strings.HasPrefix(tl.Name, "desktop_") && slices.Contains(schemaProps(t, tl), "box_id") {
			t.Errorf("%s: a bound endpoint has a box selection parameter", tl.Name)
		}
	}

	// A box of an environment without the marker has none of them.
	for _, name := range toolNames(f.svc.Tools(ctx, p, core.Binding{BoxID: tools.ID})) {
		if strings.HasPrefix(name, "desktop_") {
			t.Fatalf("%s is listed for a box without a desktop", name)
		}
	}

	// Neither does a caller without the scope, or one policy denies box:exec.
	if got := f.svc.Tools(ctx, f.principal("a", "search:use"), core.Binding{}); len(got) != 0 {
		t.Fatalf("without box:use: %v", toolNames(got))
	}

	f.authz.Deny = map[core.Action]bool{core.ActionBoxExec: true}

	for _, name := range toolNames(f.svc.Tools(ctx, p, core.Binding{BoxID: desk.ID})) {
		if strings.HasPrefix(name, "desktop_") {
			t.Fatalf("%s is listed although box:exec is denied", name)
		}
	}
}

func TestDesktopToolsCall(t *testing.T) {
	t.Parallel()

	f, sd, desk, plain := desktopFixture(t)
	ctx := f.ctx("a")
	tools := f.svc.Tools(ctx, f.principal("a"), core.Binding{})
	arg := `"box_id":"` + desk.ID + `"`

	shot := callTool(t, ctx, findTool(t, tools, ToolDesktopScreenshot), `{`+arg+`}`)
	if shot.IsError || len(shot.Images) != 1 || shot.Images[0].MediaType != "image/png" ||
		!bytes.Equal(shot.Images[0].Data, testPNG()) || !strings.Contains(shot.Text, "1280 x 800") {
		t.Fatalf("desktop_screenshot = %+v", shot)
	}

	if s, _ := shot.Structured.(map[string]any); s["width"] != 1280 || s["height"] != 800 {
		t.Fatalf("the size must be the image's own: %v", shot.Structured)
	}

	// Every command starts the desktop first, and removes the screenshot.
	if cmd := sd.last(t); !strings.HasPrefix(cmd, desktopStart) || !strings.Contains(cmd, `rm -f "$f"`) {
		t.Fatalf("screenshot command = %q", cmd)
	}

	cases := []struct {
		tool, args, command, text string
	}{
		{ToolDesktopClick, `"x":10,"y":20`, "sanddesk left-click 10 20", "Did a left click at (640, 400)."},
		{ToolDesktopClick, `"button":"right"`, "sanddesk right-click", "Did a right click at (640, 400)."},
		{ToolDesktopClick, `"x":1,"y":2,"button":"middle"`, "sanddesk middle-click 1 2", ""},
		{ToolDesktopClick, `"x":1,"y":2,"double":true`, "sanddesk double-click 1 2", "Did a double click at (640, 400)."},
		{ToolDesktopMoveMouse, `"x":0,"y":0`, "sanddesk move-mouse 0 0", "The pointer is at (640, 400)."},
		{ToolDesktopScroll, `"direction":"down","amount":3`, "sanddesk scroll down 3", "Scrolled down by 3."},
		{
			ToolDesktopScroll, `"direction":"up","x":5,"y":6`,
			"sanddesk move-mouse 5 6 >/dev/null && sanddesk scroll up 1", "Scrolled up by 1.",
		},
		{ToolDesktopDrag, `"from_x":1,"from_y":2,"to_x":3,"to_y":4`, "sanddesk drag 1 2 3 4", "Dragged from (1, 2) to (3, 4)."},
		{ToolDesktopWrite, `"text":"你好 Box"`, "sanddesk write -- '你好 Box'", "Typed 7 character(s)."},
		{ToolDesktopPress, `"keys":["ctrl","s"]`, "sanddesk press -- 'ctrl' 's'", "Pressed 2 key(s)."},
		{ToolDesktopLaunch, `"application":"org.xfce.mousepad"`, "sanddesk launch -- 'org.xfce.mousepad'", ""},
		{
			ToolDesktopLaunch, `"application":"firefox-esr","uri":"about:blank"`,
			"sanddesk launch -- 'firefox-esr' 'about:blank'", "",
		},
		{ToolDesktopOpen, `"target":"notes.txt"`, "sanddesk open -- 'notes.txt'", ""},
		{ToolDesktopWait, `"milliseconds":1500`, "sanddesk wait 1500", "Waited 1500 ms."},
		{ToolDesktopScreenSize, ``, "sanddesk get-screen-size", "The screen is 1280 x 800 pixels."},
		{ToolDesktopCursor, ``, "sanddesk get-cursor-position", "The pointer is at (640, 400)."},
	}

	for _, tc := range cases {
		args := `{` + arg
		if tc.args != "" {
			args += "," + tc.args
		}

		res := callTool(t, ctx, findTool(t, tools, tc.tool), args+`}`)
		if res.IsError || len(res.Images) != 0 || (tc.text != "" && res.Text != tc.text) {
			t.Errorf("%s(%s) = %+v", tc.tool, tc.args, res)
		}

		if got := sd.last(t); got != desktopStart+tc.command {
			t.Errorf("%s(%s) ran %q, want %q", tc.tool, tc.args, got, tc.command)
		}
	}

	// Each call is audited as box:exec under the tool's name.
	var audited bool

	for _, ev := range f.auditor.All() {
		if ev.Action == core.ActionBoxExec && ev.Reason == ToolDesktopWrite {
			audited = true
		}
	}

	if !audited {
		t.Error("desktop_write left no audit record")
	}

	// A box without a desktop is refused before anything runs.
	before := len(sd.commands)

	_, err := findTool(t, tools, ToolDesktopClick).Call(ctx, json.RawMessage(`{"box_id":"`+plain.ID+`"}`))
	wantCode(t, err, core.CodeUnsupported)

	// So are another owner's box, a denied action and bad arguments.
	_, err = findTool(t, tools, ToolDesktopClick).Call(f.ctx("b"), json.RawMessage(`{`+arg+`}`))
	wantCode(t, err, core.CodeNotFound)

	for tool, bad := range map[string]string{
		ToolDesktopClick:     `"x":1`,
		ToolDesktopMoveMouse: `"x":-1,"y":2`,
		ToolDesktopScroll:    `"direction":"left"`,
		ToolDesktopDrag:      `"from_x":1,"from_y":2,"to_x":3`,
		ToolDesktopWrite:     `"text":""`,
		ToolDesktopPress:     `"keys":["a b"]`,
		ToolDesktopLaunch:    `"application":"x","owner":"me"`,
		ToolDesktopOpen:      `"target":"a\u0000b"`,
		ToolDesktopWait:      `"milliseconds":999999`,
	} {
		_, err = findTool(t, tools, tool).Call(ctx, json.RawMessage(`{`+arg+`,`+bad+`}`))
		wantCode(t, err, core.CodeInvalid)
	}

	_, err = findTool(t, tools, ToolDesktopClick).Call(ctx, json.RawMessage(`{`+arg+`,"double":true,"button":"right"}`))
	wantCode(t, err, core.CodeInvalid)

	f.authz.Deny = map[core.Action]bool{core.ActionBoxExec: true}

	_, err = findTool(t, tools, ToolDesktopClick).Call(ctx, json.RawMessage(`{`+arg+`}`))
	wantCode(t, err, core.CodeForbidden)

	if len(sd.commands) != before {
		t.Fatalf("a refused call reached the box: %q", sd.commands[before:])
	}
}

func TestDesktopToolFailures(t *testing.T) {
	t.Parallel()

	f, sd, desk, _ := desktopFixture(t)
	ctx := f.ctx("a")
	tools := f.svc.Tools(ctx, f.principal("a"), core.Binding{BoxID: desk.ID})

	answers := map[string]func(string, func(Event)){
		"sanddesk: no such application": func(_ string, emit func(Event)) {
			emit(Event{Stdout: `{"error":"sanddesk: no such application"}` + "\n"})
			emit(Event{Exit: &Exit{Code: 1}})
		},
		"exit code 127": func(_ string, emit func(Event)) {
			emit(Event{Stderr: "bash: sanddesk: command not found\n"})
			emit(Event{Exit: &Exit{Code: 127}})
		},
		"gave no result": func(_ string, emit func(Event)) {
			emit(Event{Stdout: "not json\n"})
			emit(Event{Exit: &Exit{}})
		},
	}

	for want, answer := range answers {
		sd.mu.Lock()
		sd.answer = answer
		sd.mu.Unlock()

		res := callTool(t, ctx, findTool(t, tools, ToolDesktopLaunch), `{"application":"x"}`)
		if !res.IsError || !res.Untrusted || !strings.Contains(res.Text, want) {
			t.Errorf("want a failure with %q, got %+v", want, res)
		}
	}

	// A screenshot that is not a PNG, or too large, is not passed on.
	for want, body := range map[string]string{
		"not a PNG": base64.StdEncoding.EncodeToString([]byte("GIF89a, not a PNG image at all")),
		"larger":    strings.Repeat("A", maxDesktopOutput),
	} {
		sd.mu.Lock()
		sd.answer = func(_ string, emit func(Event)) {
			emit(Event{Stdout: `{"path":"x","bytes":1}` + "\n" + body})
			emit(Event{Exit: &Exit{}})
		}
		sd.mu.Unlock()

		res := callTool(t, ctx, findTool(t, tools, ToolDesktopScreenshot), `{}`)
		if !res.IsError || len(res.Images) != 0 || !strings.Contains(res.Text, want) {
			t.Errorf("want a failure with %q, got %.200s (%d images)", want, res.Text, len(res.Images))
		}
	}
}

// TestDesktopQuoting runs the composed command lines in a real shell with a
// sanddesk that prints its arguments: whatever a caller gives arrives as one
// argument, unchanged, and nothing of it is run.
func TestDesktopQuoting(t *testing.T) {
	t.Parallel()

	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}

	hostile := []string{
		"-x", "--delay", "--", "'; rm -rf /; echo '", "$(id)", "`id`", "a\nb", "你好，世界", `"quoted" \ back`,
		"$HOME", "a;b|c&d>e", "'", "''", " lead and trail ", "*", "~",
	}

	for _, v := range hostile {
		script := `sanddesk() { for a in "$@"; do printf '<%s>' "$a"; done; }; ` + desktopCommand([]string{"write"}, v, v)

		out, err := exec.CommandContext(context.Background(), sh, "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%q: %v: %s", v, err, out)
		}

		if want := "<write><--><" + v + "><" + v + ">"; string(out) != want {
			t.Errorf("%q arrived as %q, want %q", v, out, want)
		}
	}
}
