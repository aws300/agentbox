package box

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// MCP tool names (docs/architecture.zh.md §7.2).
const (
	ToolCreate         = "box_create"
	ToolStop           = "box_stop"
	ToolExecuteCode    = "box_execute_code"
	ToolExecuteCommand = "box_execute_command"
	ToolWriteFiles     = "box_write_files"
	ToolReadFiles      = "box_read_files"
	ToolListFiles      = "box_list_files"
	ToolRemoveFiles    = "box_remove_files"
)

// maxToolOutput bounds what one tool result returns to the model. A command
// that prints a megabyte must not consume the model's context; the model is
// told that the output was cut and can narrow its command.
const maxToolOutput = 30_000

// Tool arguments. None of them names a principal, and on an endpoint bound
// to a box none of them names a box.
type (
	createArgs struct {
		Environment        string `json:"environment"`
		Name               string `json:"name"`
		IdleTimeoutSeconds int64  `json:"idle_timeout_seconds"`
	}
	boxArgs struct {
		BoxID string `json:"box_id"`
	}
	codeArgs struct {
		BoxID        string `json:"box_id"`
		Code         string `json:"code"`
		Language     string `json:"language"`
		ClearContext bool   `json:"clear_context"`
	}
	commandArgs struct {
		BoxID          string `json:"box_id"`
		Command        string `json:"command"`
		TimeoutSeconds int64  `json:"timeout_seconds"`
	}
	fileArg struct {
		Path string `json:"path"`
		Text string `json:"text"`
	}
	writeArgs struct {
		BoxID string    `json:"box_id"`
		Files []fileArg `json:"files"`
	}
	pathsArgs struct {
		BoxID string   `json:"box_id"`
		Paths []string `json:"paths"`
	}
	listArgs struct {
		BoxID string `json:"box_id"`
		Path  string `json:"path"`
	}
)

// Tools implements core.ToolProvider: the box tools the principal may see on
// an endpoint with this binding. Being listed is not being allowed: every
// call goes through the same checks as the RPC entrance.
func (s *Service) Tools(ctx context.Context, p *core.Principal, bind core.Binding) []core.Tool {
	if p == nil || !p.HasScope(core.ScopeBoxUse) {
		return nil
	}

	if bind.BoxID != "" {
		return s.boundTools(ctx, p, bind.BoxID)
	}

	// Unbound: a tool is listed when at least one environment permits it.
	var (
		create  []*config.Environment
		caps    Capabilities
		may     = map[core.Action]bool{}
		desktop bool
	)

	for i := range s.cfg.Environments {
		env, be, ok := s.environment(s.cfg.Environments[i].Name)
		if !ok || be == nil {
			continue
		}

		res := core.Environment(env.Name, "")
		if s.authz.Allowed(ctx, p, core.ActionBoxCreate, res) {
			create = append(create, env)
		}

		c := be.Capabilities(env)

		for _, a := range []core.Action{core.ActionBoxStop, core.ActionBoxExec, core.ActionBoxFiles} {
			if !s.authz.Allowed(ctx, p, a, res) {
				continue
			}

			may[a] = true

			switch a { //nolint:exhaustive // only the two actions with capabilities
			case core.ActionBoxExec:
				caps.ExecuteCode = caps.ExecuteCode || c.ExecuteCode
				caps.ExecuteCommand = caps.ExecuteCommand || c.ExecuteCommand
				desktop = desktop || (c.ExecuteCommand && hasDesktop(env))
			case core.ActionBoxFiles:
				caps.Files = caps.Files || c.Files
			}
		}
	}

	var tools []core.Tool
	if len(create) > 0 {
		tools = append(tools, s.createTool(create))
	}

	return append(tools, s.boxTools("", may, caps, desktop)...)
}

// boundTools are the tools of /mcp/boxes/{box_id}: no box selection, no
// creation, and only what the box's environment supports and permits.
func (s *Service) boundTools(ctx context.Context, p *core.Principal, boxID string) []core.Tool {
	rec, err := s.load(ctx, p, boxID)
	if err != nil {
		return nil
	}

	env, be, ok := s.environment(rec.Environment)
	if !ok || be == nil {
		return nil
	}

	res := core.Environment(rec.Environment, rec.ID)
	may := map[core.Action]bool{}

	for _, a := range []core.Action{core.ActionBoxStop, core.ActionBoxExec, core.ActionBoxFiles} {
		may[a] = s.authz.Allowed(ctx, p, a, res)
	}

	return s.boxTools(rec.ID, may, be.Capabilities(env), hasDesktop(env))
}

// schema builds a JSON Schema object. On an unbound endpoint it gets the
// box_id property; on a bound one there is no way to name a box.
func schema(bound bool, properties string, required ...string) json.RawMessage {
	if !bound {
		if properties != "" {
			properties = "," + properties
		}

		properties = `"box_id":{"type":"string","description":"The id of the box, as returned by box_create."}` +
			properties
		required = append([]string{"box_id"}, required...)
	}

	req, _ := json.Marshal(required) //nolint:errchkjson // a slice of strings

	return json.RawMessage(`{"type":"object","properties":{` + properties + `},"required":` + string(req) +
		`,"additionalProperties":false}`)
}

// decode parses tool arguments strictly: an unknown property, such as a
// box_id on a bound endpoint, is an error rather than silently ignored.
func decode(args json.RawMessage, into any) error {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}

	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()

	err := dec.Decode(into)
	if err != nil {
		return core.Invalid("invalid arguments: %s", strings.TrimPrefix(err.Error(), "json: "))
	}

	return nil
}

func (s *Service) createTool(envs []*config.Environment) core.Tool {
	names := make([]string, 0, len(envs))

	var desc strings.Builder

	desc.WriteString("Create an isolated box (a sandbox session) and return its id. " +
		"Pass the same name again to get the same box back instead of a new one. Environments:")

	for _, env := range envs {
		names = append(names, env.Name)
		desc.WriteString("\n- " + env.Name)

		if env.Description != "" {
			desc.WriteString(": " + env.Description)
		}
	}

	enum, _ := json.Marshal(names) //nolint:errchkjson // a slice of strings

	return core.Tool{
		Name:        ToolCreate,
		Title:       "Create box",
		Description: desc.String(),
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"environment":{"type":"string","enum":` + string(enum) +
			`,"description":"The environment to create the box from."},` +
			`"name":{"type":"string","maxLength":63,` +
			`"description":"Optional name. Makes the creation safe to repeat."},` +
			`"idle_timeout_seconds":{"type":"integer","minimum":1,` +
			`"description":"Optional. Stop the box after this long without a call."}` +
			`},"required":["environment"],"additionalProperties":false}`),
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a createArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			b, err := s.Create(ctx, CreateRequest{
				Environment: a.Environment,
				Name:        a.Name,
				IdleTimeout: time.Duration(a.IdleTimeoutSeconds) * time.Second,
			})
			if err != nil {
				return nil, err
			}

			return &core.ToolResult{
				Text: fmt.Sprintf("Box %s is ready (environment %s). It ends at %s, or after %s without a call.",
					b.ID, b.Environment, b.ExpiresAt.UTC().Format(time.RFC3339), b.IdleTimeout),
				Structured: boxSummary(b),
			}, nil
		},
	}
}

func boxSummary(b *Box) map[string]any {
	return map[string]any{
		"box_id":               b.ID,
		"name":                 b.Name,
		"environment":          b.Environment,
		"state":                string(b.State),
		"expire_time":          b.ExpiresAt.UTC().Format(time.RFC3339),
		"idle_timeout_seconds": int64(b.IdleTimeout / time.Second),
	}
}

// boxTools are the tools that act on one box. bound is the box of a bound
// endpoint, or "" when the box comes from the box_id argument. desktop says
// that the box's environment (unbound: one the caller may use) has a desktop.
func (s *Service) boxTools(bound string, may map[core.Action]bool, caps Capabilities, desktop bool) []core.Tool {
	b := toolBuilder{svc: s, bound: bound}

	var tools []core.Tool

	if may[core.ActionBoxStop] {
		tools = append(tools, b.stop())
	}

	if may[core.ActionBoxExec] && caps.ExecuteCode {
		tools = append(tools, b.executeCode())
	}

	if may[core.ActionBoxExec] && caps.ExecuteCommand {
		tools = append(tools, b.executeCommand())
	}

	if may[core.ActionBoxFiles] && caps.Files {
		tools = append(tools, b.writeFiles(), b.readFiles(), b.listFiles(), b.removeFiles())
	}

	if may[core.ActionBoxExec] && caps.ExecuteCommand && desktop {
		tools = append(tools, b.desktopTools()...)
	}

	return tools
}

// toolBuilder builds the tools of one endpoint.
type toolBuilder struct {
	svc *Service
	// bound is the box of a bound endpoint, or "".
	bound string
}

func (b toolBuilder) schema(properties string, required ...string) json.RawMessage {
	return schema(b.bound != "", properties, required...)
}

// box is the box a call acts on. On a bound endpoint that is the bound box
// and nothing else: a box_id argument is refused, not ignored.
func (b toolBuilder) box(arg string) (string, error) {
	if b.bound == "" {
		return arg, nil
	}

	if arg != "" {
		return "", core.Invalid("this endpoint is bound to one box and takes no box_id")
	}

	return b.bound, nil
}

func (b toolBuilder) stop() core.Tool {
	return core.Tool{
		Name:        ToolStop,
		Title:       "Stop box",
		Description: "Stop a box and discard its files and interpreter state. This cannot be undone.",
		InputSchema: b.schema(""),
		Destructive: true,
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a boxArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			id, err := b.box(a.BoxID)
			if err != nil {
				return nil, err
			}

			stopped, err := b.svc.Stop(ctx, id)
			if err != nil {
				return nil, err
			}

			return &core.ToolResult{
				Text:       fmt.Sprintf("Box %s is %s.", stopped.ID, stopped.State),
				Structured: boxSummary(stopped),
			}, nil
		},
	}
}

func (b toolBuilder) executeCode() core.Tool {
	return core.Tool{
		Name:  ToolExecuteCode,
		Title: "Run code",
		Description: "Run code in the box's isolated interpreter and return its output. " +
			"Python by default; variables persist between calls in the same box.",
		InputSchema: b.schema(
			`"code":{"type":"string","description":"The source code to run."},`+
				`"language":{"type":"string","enum":["python","javascript","typescript"],`+
				`"description":"Default python."},`+
				`"clear_context":{"type":"boolean","description":"Reset the interpreter's variables before running."}`,
			"code"),
		Destructive: true,
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a codeArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			id, err := b.box(a.BoxID)
			if err != nil {
				return nil, err
			}

			if a.Language == "" {
				a.Language = LangPython
			}

			var out execOutput

			req := CodeRequest{Language: a.Language, Code: a.Code, ClearContext: a.ClearContext}

			err = b.svc.ExecuteCode(ctx, id, req, out.add)
			if err != nil {
				return nil, err
			}

			return out.result(), nil
		},
	}
}

func (b toolBuilder) executeCommand() core.Tool {
	return core.Tool{
		Name:        ToolExecuteCommand,
		Title:       "Run command",
		Description: "Run a shell command in the box and return its output and exit code.",
		InputSchema: b.schema(
			`"command":{"type":"string","description":"The shell command line to run."},`+
				`"timeout_seconds":{"type":"integer","minimum":1,"description":"Optional limit for the command."}`,
			"command"),
		Destructive: true,
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a commandArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			id, err := b.box(a.BoxID)
			if err != nil {
				return nil, err
			}

			var out execOutput

			req := CommandRequest{Command: a.Command, Timeout: time.Duration(a.TimeoutSeconds) * time.Second}

			err = b.svc.ExecuteCommand(ctx, id, req, out.add)
			if err != nil {
				return nil, err
			}

			return out.result(), nil
		},
	}
}

const pathsSchema = `"paths":{"type":"array","minItems":1,"items":{"type":"string"},` +
	`"description":"Paths relative to the box's working directory."}`

func (b toolBuilder) writeFiles() core.Tool {
	return core.Tool{
		Name:        ToolWriteFiles,
		Title:       "Write files",
		Description: "Create or overwrite text files in the box.",
		InputSchema: b.schema(
			`"files":{"type":"array","minItems":1,"description":"The files to create or overwrite.",`+
				`"items":{"type":"object","properties":{`+
				`"path":{"type":"string","description":"Path relative to the box's working directory."},`+
				`"text":{"type":"string","description":"The file's full text content."}},`+
				`"required":["path","text"],"additionalProperties":false}}`,
			"files"),
		Destructive: true,
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a writeArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			id, err := b.box(a.BoxID)
			if err != nil {
				return nil, err
			}

			files := make([]File, 0, len(a.Files))
			for _, f := range a.Files {
				files = append(files, File{Path: f.Path, Text: f.Text})
			}

			err = b.svc.WriteFiles(ctx, id, files)
			if err != nil {
				return nil, err
			}

			return &core.ToolResult{Text: "Wrote " + strconv.Itoa(len(files)) + " file(s)."}, nil
		},
	}
}

func (b toolBuilder) readFiles() core.Tool {
	return core.Tool{
		Name:        ToolReadFiles,
		Title:       "Read files",
		Description: "Read text files from the box.",
		InputSchema: b.schema(pathsSchema, "paths"),
		ReadOnly:    true,
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a pathsArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			id, err := b.box(a.BoxID)
			if err != nil {
				return nil, err
			}

			files, err := b.svc.ReadFiles(ctx, id, a.Paths)
			if err != nil {
				return nil, err
			}

			return &core.ToolResult{Text: renderFiles(files), Untrusted: true}, nil
		},
	}
}

func (b toolBuilder) listFiles() core.Tool {
	return core.Tool{
		Name:        ToolListFiles,
		Title:       "List files",
		Description: "List a directory in the box.",
		InputSchema: b.schema(`"path":{"type":"string","description":` +
			`"Directory to list, relative to the working directory. Default: the working directory."}`),
		ReadOnly: true,
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a listArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			id, err := b.box(a.BoxID)
			if err != nil {
				return nil, err
			}

			infos, err := b.svc.ListFiles(ctx, id, a.Path)
			if err != nil {
				return nil, err
			}

			return &core.ToolResult{Text: renderListing(infos), Untrusted: true}, nil
		},
	}
}

func (b toolBuilder) removeFiles() core.Tool {
	return core.Tool{
		Name:        ToolRemoveFiles,
		Title:       "Remove files",
		Description: "Delete files in the box.",
		InputSchema: b.schema(pathsSchema, "paths"),
		Destructive: true,
		Call: func(ctx context.Context, args json.RawMessage) (*core.ToolResult, error) {
			var a pathsArgs

			err := decode(args, &a)
			if err != nil {
				return nil, err
			}

			id, err := b.box(a.BoxID)
			if err != nil {
				return nil, err
			}

			err = b.svc.RemoveFiles(ctx, id, a.Paths)
			if err != nil {
				return nil, err
			}

			return &core.ToolResult{Text: "Removed " + strconv.Itoa(len(a.Paths)) + " path(s)."}, nil
		},
	}
}

// execOutput collects the events of an execution for a tool result.
type execOutput struct {
	stdout, stderr strings.Builder
	exit           Exit
}

func (o *execOutput) add(ev Event) {
	switch {
	case ev.Exit != nil:
		o.exit = *ev.Exit
	case ev.Stderr != "":
		o.stderr.WriteString(ev.Stderr)
	default:
		o.stdout.WriteString(ev.Stdout)
	}
}

// result renders the execution the way a model already knows from a shell
// tool: the output first, then stderr and the exit code only when there is
// something to say.
func (o *execOutput) result() *core.ToolResult {
	var parts []string

	if out := o.stdout.String(); strings.TrimSpace(out) != "" {
		parts = append(parts, strings.TrimRight(truncate(out), "\n"))
	}

	if errOut := o.stderr.String(); strings.TrimSpace(errOut) != "" {
		parts = append(parts, "[stderr]\n"+strings.TrimRight(truncate(errOut), "\n"))
	}

	if o.exit.Error != "" {
		parts = append(parts, "[error] "+truncate(o.exit.Error))
	}

	if o.exit.Code != 0 {
		parts = append(parts, "[exit code "+strconv.Itoa(o.exit.Code)+"]")
	}

	text := "(no output)"
	if len(parts) > 0 {
		text = strings.Join(parts, "\n")
	}

	return &core.ToolResult{
		Text:      text,
		IsError:   o.exit.Code != 0 || o.exit.Error != "",
		Untrusted: true,
	}
}

// truncate keeps the head and the tail of a long output: a build log's first
// error and its final status are both more useful than either end alone.
func truncate(s string) string {
	if len(s) <= maxToolOutput {
		return s
	}

	const (
		head = maxToolOutput * 2 / 3
		tail = maxToolOutput - head
	)

	return strings.ToValidUTF8(s[:head], "") + "\n...[" + strconv.Itoa(len(s)-maxToolOutput) + " bytes omitted]...\n" +
		strings.ToValidUTF8(s[len(s)-tail:], "")
}

func renderFiles(files []File) string {
	if len(files) == 0 {
		return "(no files)"
	}

	// The budget is shared, so one large file cannot crowd out the rest.
	budget := maxToolOutput / len(files)

	var b strings.Builder

	for _, f := range files {
		b.WriteString("=== " + f.Path + " ===\n")

		if f.Binary {
			fmt.Fprintf(&b, "(binary, %d bytes, not shown)\n", len(f.Data))

			continue
		}

		text := f.Text
		if len(text) > budget {
			text = strings.ToValidUTF8(text[:budget], "") +
				"\n...[" + strconv.Itoa(len(f.Text)-budget) + " bytes omitted]..."
		}

		b.WriteString(text)

		if !strings.HasSuffix(text, "\n") {
			b.WriteString("\n")
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func renderListing(infos []FileInfo) string {
	if len(infos) == 0 {
		return "(empty)"
	}

	var b strings.Builder

	for _, fi := range infos {
		if fi.Directory {
			b.WriteString(strings.TrimSuffix(fi.Path, "/") + "/\n")

			continue
		}

		b.WriteString(fi.Path)

		// Not every backend reports sizes.
		if fi.Size > 0 {
			b.WriteString("  (" + strconv.FormatInt(fi.Size, 10) + " bytes)")
		}

		b.WriteString("\n")
	}

	return truncate(strings.TrimRight(b.String(), "\n"))
}
