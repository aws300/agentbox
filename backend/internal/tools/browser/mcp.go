package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// Names of the MCP tools of this capability.
const (
	ToolStart    = "browser_start"
	ToolStop     = "browser_stop"
	ToolConnect  = "browser_connect"
	ToolLiveView = "browser_live_view"
)

// The descriptions and schemas are static. No tool has an identity
// parameter, and no tool result holds a ticket, a presigned address or an
// AWS address: a model reads these results.
var (
	startSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "environment": {
      "type": "string",
      "maxLength": 63,
      "pattern": "^[a-z0-9][a-z0-9-]*$",
      "description": "Browser environment defined by the administrator. Omit for the default, \"browser\"."
    },
    "name": {
      "type": "string",
      "maxLength": 63,
      "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]*$",
      "description": "Optional name. Starting the same name again returns the same browser, which makes a retry safe."
    },
    "profile": {
      "type": "string",
      "maxLength": 63,
      "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]*$",
      "description": "Optional name of a profile saved earlier with browser_stop: restores its cookies and local storage."
    }
  },
  "additionalProperties": false
}`)

	stopSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "browser_id": {"type": "string", "maxLength": 64, "description": "Id returned by browser_start."},
    "save_profile": {
      "type": "string",
      "maxLength": 63,
      "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]*$",
      "description": "Save cookies and local storage under this profile name before stopping."
    }
  },
  "required": ["browser_id"],
  "additionalProperties": false
}`)

	idSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "browser_id": {"type": "string", "maxLength": 64, "description": "Id returned by browser_start."}
  },
  "required": ["browser_id"],
  "additionalProperties": false
}`)
)

const (
	startDescription = "Start a cloud browser session. Returns its id. The browser has no click or type tools here: " +
		"drive it with a CDP client (Playwright, Browser Use) connected to the address from browser_connect."
	stopDescription    = "Stop a cloud browser session, optionally saving its cookies and local storage as a profile."
	connectDescription = "Get the CDP WebSocket address of a browser. The address contains no credential: the CDP " +
		"client must send the caller's agentbox access token as 'Authorization: Bearer <token>' on the WebSocket " +
		"upgrade. Only one CDP client can be connected to a browser at a time."
	liveViewDescription = "Get a link to the page where the user can watch this browser and take over, for example " +
		"to type a password. Show the link to the user. It grants nothing by itself: the user must sign in and " +
		"confirm on that page. While the user is in control, CDP connections are refused."
)

// Tools implements core.ToolProvider. A tool is listed when the token has
// its scope and policy allows its action on at least one browser
// environment. An endpoint bound to a box has no browser tools. Being listed
// is not being allowed: every call authorizes again.
func (s *Service) Tools(ctx context.Context, p *core.Principal, bind core.Binding) []core.Tool {
	if p == nil || bind.BoxID != "" {
		return nil
	}

	var tools []core.Tool

	if s.listed(ctx, p, core.ScopeBrowserUse, core.ActionBrowserStart) {
		tools = append(tools, core.Tool{
			Name: ToolStart, Title: "Start browser", Description: startDescription,
			InputSchema: startSchema, Call: s.toolStart,
		})
	}

	if s.listed(ctx, p, core.ScopeBrowserUse, core.ActionBrowserStop) {
		tools = append(tools, core.Tool{
			Name: ToolStop, Title: "Stop browser", Description: stopDescription,
			InputSchema: stopSchema, Destructive: true, Call: s.toolStop,
		})
	}

	if s.listed(ctx, p, core.ScopeBrowserCDP, core.ActionBrowserAutomate) {
		tools = append(tools, core.Tool{
			Name: ToolConnect, Title: "Browser CDP address", Description: connectDescription,
			InputSchema: idSchema, ReadOnly: true, Call: s.toolConnect,
		})
	}

	// A workload has no user who could confirm, and without a view page
	// there is nothing to link to.
	if s.cfg.Server.ViewPageURL != "" && p.Kind != core.KindWorkload &&
		s.listed(ctx, p, core.ScopeBrowserView, core.ActionBrowserView) {
		tools = append(tools, core.Tool{
			Name: ToolLiveView, Title: "Browser live view", Description: liveViewDescription,
			InputSchema: idSchema, Call: s.toolLiveView,
		})
	}

	return tools
}

// listed reports whether p has scope and may perform action on any browser
// environment. For listing only; it writes no audit record.
func (s *Service) listed(ctx context.Context, p *core.Principal, scope string, action core.Action) bool {
	if !p.HasScope(scope) {
		return false
	}

	for i := range s.cfg.Environments {
		env := &s.cfg.Environments[i]
		if env.Backend == config.BackendBrowser && s.authz.Allowed(ctx, p, action, core.Environment(env.Name, "")) {
			return true
		}
	}

	return false
}

// browserOutput is the structured form of a browser in a tool result.
type browserOutput struct {
	BrowserID   string `json:"browser_id"`
	Name        string `json:"name,omitempty"`
	Environment string `json:"environment"`
	State       string `json:"state"`
	Control     string `json:"control"`
	ExpiresAt   string `json:"expires_at"`
}

func output(b *Browser) browserOutput {
	return browserOutput{
		BrowserID:   b.ID,
		Name:        b.Name,
		Environment: b.Environment,
		State:       string(b.State),
		Control:     string(b.Control),
		ExpiresAt:   b.ExpiresAt.UTC().Format(time.RFC3339),
	}
}

func decodeArgs(raw json.RawMessage, into any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	err := dec.Decode(into)
	if err != nil {
		return core.Invalid("arguments: %v", err)
	}

	return nil
}

func (s *Service) toolStart(ctx context.Context, raw json.RawMessage) (*core.ToolResult, error) {
	var args struct {
		Environment string `json:"environment"`
		Name        string `json:"name"`
		Profile     string `json:"profile"`
	}

	err := decodeArgs(raw, &args)
	if err != nil {
		return nil, err
	}

	b, err := s.Start(ctx, StartRequest{Environment: args.Environment, Name: args.Name, Profile: args.Profile})
	if err != nil {
		return nil, err
	}

	return &core.ToolResult{
		Text: fmt.Sprintf("Browser %s is %s in environment %q until %s. Call %s for its CDP address.",
			b.ID, b.State, b.Environment, b.ExpiresAt.UTC().Format(time.RFC3339), ToolConnect),
		Structured: output(b),
	}, nil
}

func (s *Service) toolStop(ctx context.Context, raw json.RawMessage) (*core.ToolResult, error) {
	var args struct {
		BrowserID   string `json:"browser_id"`
		SaveProfile string `json:"save_profile"`
	}

	err := decodeArgs(raw, &args)
	if err != nil {
		return nil, err
	}

	b, err := s.Stop(ctx, args.BrowserID, args.SaveProfile)
	if err != nil {
		return nil, err
	}

	text := fmt.Sprintf("Browser %s is %s.", b.ID, b.State)
	if args.SaveProfile != "" {
		text += fmt.Sprintf(" Its cookies and local storage were saved as profile %q.", args.SaveProfile)
	}

	return &core.ToolResult{Text: text, Structured: output(b)}, nil
}

func (s *Service) toolConnect(ctx context.Context, raw json.RawMessage) (*core.ToolResult, error) {
	var args struct {
		BrowserID string `json:"browser_id"`
	}

	err := decodeArgs(raw, &args)
	if err != nil {
		return nil, err
	}

	// Connect, never CreateTicket: a ticket must not reach a model.
	cdpURL, expires, err := s.Connect(ctx, args.BrowserID)
	if err != nil {
		return nil, err
	}

	return &core.ToolResult{
		Text: fmt.Sprintf("CDP address: %s\nIt contains no credential. The CDP client must send the agentbox access "+
			"token as 'Authorization: Bearer <token>' on the WebSocket upgrade. One client at a time. "+
			"The browser ends at %s.", cdpURL, expires.UTC().Format(time.RFC3339)),
		Structured: struct {
			CDPURL    string `json:"cdp_url"`
			Auth      string `json:"auth"`
			ExpiresAt string `json:"expires_at"`
		}{CDPURL: cdpURL, Auth: "authorization_header_bearer_access_token", ExpiresAt: expires.UTC().Format(time.RFC3339)},
	}, nil
}

func (s *Service) toolLiveView(ctx context.Context, raw json.RawMessage) (*core.ToolResult, error) {
	var args struct {
		BrowserID string `json:"browser_id"`
	}

	err := decodeArgs(raw, &args)
	if err != nil {
		return nil, err
	}

	page, expires, err := s.RequestLiveView(ctx, args.BrowserID)
	if err != nil {
		return nil, err
	}

	return &core.ToolResult{
		Text: fmt.Sprintf("View page: %s\nShow this link to the user. They must sign in and confirm on that page "+
			"before they can watch or take over the browser. The link expires at %s.",
			page, expires.UTC().Format(time.RFC3339)),
		Structured: struct {
			ViewPageURL string `json:"view_page_url"`
			ExpiresAt   string `json:"expires_at"`
		}{ViewPageURL: page, ExpiresAt: expires.UTC().Format(time.RFC3339)},
	}, nil
}
