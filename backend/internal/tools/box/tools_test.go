package box

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/aws300/agentbox/backend/internal/core"
)

func toolNames(tools []core.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Name)
	}

	return names
}

func findTool(t *testing.T, tools []core.Tool, name string) core.Tool {
	t.Helper()

	for _, tl := range tools {
		if tl.Name == name {
			return tl
		}
	}

	t.Fatalf("tool %s is not listed: %v", name, toolNames(tools))

	return core.Tool{}
}

func callTool(t *testing.T, ctx context.Context, tl core.Tool, args string) *core.ToolResult {
	t.Helper()

	res, err := tl.Call(ctx, json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s(%s): %v", tl.Name, args, err)
	}

	return res
}

// schemaProps returns the property names of a tool's input schema and checks
// that it is a closed object without an identity property.
func schemaProps(t *testing.T, tl core.Tool) []string {
	t.Helper()

	var sch struct {
		Type       string                     `json:"type"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
		Additional *bool                      `json:"additionalProperties"`
	}

	err := json.Unmarshal(tl.InputSchema, &sch)
	if err != nil {
		t.Fatalf("%s: schema is not JSON: %v\n%s", tl.Name, err, tl.InputSchema)
	}

	if sch.Type != "object" || sch.Additional == nil || *sch.Additional {
		t.Fatalf("%s: schema must be a closed object: %s", tl.Name, tl.InputSchema)
	}

	props := make([]string, 0, len(sch.Properties))

	for name := range sch.Properties {
		props = append(props, name)

		for _, banned := range []string{"user", "org", "tenant", "owner", "dept", "project"} {
			if strings.Contains(name, banned) {
				t.Fatalf("%s: identity property %q", tl.Name, name)
			}
		}
	}

	for _, name := range sch.Required {
		if !slices.Contains(props, name) {
			t.Fatalf("%s: required %q is not a property", tl.Name, name)
		}
	}

	return props
}

func TestToolsUnbound(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	p := f.principal("a")
	ctx := f.ctx("a")
	tools := f.svc.Tools(ctx, p, core.Binding{})

	want := []string{
		ToolCreate, ToolStop, ToolExecuteCode, ToolExecuteCommand,
		ToolWriteFiles, ToolReadFiles, ToolListFiles, ToolRemoveFiles,
	}
	if got := toolNames(tools); !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}

	for _, tl := range tools {
		props := schemaProps(t, tl)
		if (tl.Name == ToolCreate) == slices.Contains(props, "box_id") {
			t.Fatalf("%s: box_id property = %v", tl.Name, props)
		}
	}

	create := findTool(t, tools, ToolCreate)
	if !strings.Contains(create.Description, "- code: Python and shell.") || !strings.Contains(create.Description, "- tools") ||
		strings.Contains(create.Description, "browser") {
		t.Fatalf("description = %q", create.Description)
	}

	res := callTool(t, ctx, create, `{"environment":"code","name":"n1"}`)

	id, _ := res.Structured.(map[string]any)["box_id"].(string)
	if len(id) != 32 || !strings.Contains(res.Text, id) || res.Untrusted {
		t.Fatalf("box_create = %+v", res)
	}

	arg := `"box_id":"` + id + `"`

	res = callTool(t, ctx, findTool(t, tools, ToolExecuteCode), `{`+arg+`,"code":"print(1)"}`)
	if res.Text != "ran python" || !res.Untrusted || res.IsError {
		t.Fatalf("box_execute_code = %+v", res)
	}

	// A failing command is a tool-level error with its output, not a failed call.
	res = callTool(t, ctx, findTool(t, tools, ToolExecuteCommand), `{`+arg+`,"command":"make"}`)
	if res.Text != "$ make\n[stderr]\nwarn\n[exit code 3]" || !res.Untrusted || !res.IsError {
		t.Fatalf("box_execute_command = %+v", res)
	}

	res = callTool(t, ctx, findTool(t, tools, ToolWriteFiles), `{`+arg+`,"files":[{"path":"a.txt","text":"hi"}]}`)
	if res.Text != "Wrote 1 file(s)." {
		t.Fatalf("box_write_files = %+v", res)
	}

	res = callTool(t, ctx, findTool(t, tools, ToolReadFiles), `{`+arg+`,"paths":["a.txt","b.txt"]}`)
	if res.Text != "=== a.txt ===\ncontent of a.txt\n=== b.txt ===\ncontent of b.txt" || !res.Untrusted {
		t.Fatalf("box_read_files = %+v", res)
	}

	res = callTool(t, ctx, findTool(t, tools, ToolListFiles), `{`+arg+`}`)
	if res.Text != "src/\na.txt  (3 bytes)" || !res.Untrusted {
		t.Fatalf("box_list_files = %+v", res)
	}

	res = callTool(t, ctx, findTool(t, tools, ToolRemoveFiles), `{`+arg+`,"paths":["a.txt"]}`)
	if res.Text != "Removed 1 path(s)." {
		t.Fatalf("box_remove_files = %+v", res)
	}

	res = callTool(t, ctx, findTool(t, tools, ToolStop), `{`+arg+`}`)
	if !strings.Contains(res.Text, "stopped") {
		t.Fatalf("box_stop = %+v", res)
	}

	// A call is authorized again: another owner's box does not exist, and an
	// unknown argument is refused.
	_, err := findTool(t, tools, ToolExecuteCommand).Call(f.ctx("b"), json.RawMessage(`{`+arg+`,"command":"ls"}`))
	wantCode(t, err, core.CodeNotFound)

	_, err = create.Call(ctx, json.RawMessage(`{"environment":"code","owner":"x"}`))
	wantCode(t, err, core.CodeInvalid)
}

func TestToolsFilteredByPolicy(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.authz.Deny = map[core.Action]bool{core.ActionBoxCreate: true, core.ActionBoxExec: true}

	got := toolNames(f.svc.Tools(f.ctx("a"), f.principal("a"), core.Binding{}))
	want := []string{ToolStop, ToolWriteFiles, ToolReadFiles, ToolListFiles, ToolRemoveFiles}

	if !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}

	// A hidden tool that is called anyway is still refused.
	f.authz.Deny = nil
	hidden := findTool(t, f.svc.Tools(f.ctx("a"), f.principal("a"), core.Binding{}), ToolCreate)
	f.authz.Deny = map[core.Action]bool{core.ActionBoxCreate: true}

	_, err := hidden.Call(f.ctx("a"), json.RawMessage(`{"environment":"code"}`))
	wantCode(t, err, core.CodeForbidden)

	if starts, _, _ := f.be.counts(); starts != 0 {
		t.Fatalf("starts = %d", starts)
	}
}

func TestToolsBound(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	ctx := f.ctx("a")
	p := f.principal("a")
	code := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	rt := mustCreate(t, f, "a", CreateRequest{Environment: "tools"})
	other := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	tools := f.svc.Tools(ctx, p, core.Binding{BoxID: code.ID})
	want := []string{
		ToolStop, ToolExecuteCode, ToolExecuteCommand, ToolWriteFiles, ToolReadFiles, ToolListFiles, ToolRemoveFiles,
	}

	if got := toolNames(tools); !slices.Equal(got, want) {
		t.Fatalf("bound tools = %v, want %v", got, want)
	}

	for _, tl := range tools {
		if slices.Contains(schemaProps(t, tl), "box_id") {
			t.Fatalf("%s: a bound endpoint has a box selection parameter", tl.Name)
		}
	}

	// The environment's capabilities filter the list.
	if got := toolNames(f.svc.Tools(ctx, p, core.Binding{BoxID: rt.ID})); slices.Contains(got, ToolExecuteCode) ||
		!slices.Contains(got, ToolExecuteCommand) {
		t.Fatalf("tools of a runtime box = %v", got)
	}

	// A box of another owner, or no box, binds to nothing.
	if got := f.svc.Tools(f.ctx("b"), f.principal("b"), core.Binding{BoxID: code.ID}); len(got) != 0 {
		t.Fatalf("another owner sees %v", toolNames(got))
	}

	// The model cannot select another box.
	exec := findTool(t, tools, ToolExecuteCommand)

	_, err := exec.Call(ctx, json.RawMessage(`{"box_id":"`+other.ID+`","command":"ls"}`))
	wantCode(t, err, core.CodeInvalid)

	res := callTool(t, ctx, exec, `{"command":"ls"}`)
	if !strings.HasPrefix(res.Text, "$ ls") {
		t.Fatalf("result = %+v", res)
	}

	// box_stop acts on the bound box.
	callTool(t, ctx, findTool(t, tools, ToolStop), `{}`)

	if f.record(t, "a", code.ID).State != core.StateStopped || f.record(t, "a", other.ID).State != core.StateReady {
		t.Fatal("box_stop did not stop exactly the bound box")
	}
}

func TestTruncate(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", 20_000) + strings.Repeat("b", 20_000) + strings.Repeat("c", 20_000)
	got := truncate(long)

	if len(got) > maxToolOutput+64 || !strings.HasPrefix(got, "aaa") || !strings.HasSuffix(got, "ccc") ||
		!strings.Contains(got, "[30000 bytes omitted]") {
		t.Fatalf("truncate: len = %d", len(got))
	}

	if truncate("short") != "short" {
		t.Fatal("a short output was changed")
	}

	var out execOutput

	if res := out.result(); res.Text != "(no output)" || res.IsError {
		t.Fatalf("empty result = %+v", res)
	}

	files := renderFiles([]File{{Path: "big", Text: long}, {Path: "bin", Data: []byte{1, 2}, Binary: true}})
	if len(files) > maxToolOutput || !strings.Contains(files, "=== bin ===\n(binary, 2 bytes, not shown)") {
		t.Fatalf("renderFiles: len = %d", len(files))
	}
}
