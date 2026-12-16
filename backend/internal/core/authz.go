package core

import "context"

// Scope is a value of the access token's scope claim. A scope caps what a call
// may do; policy decides within it (docs/architecture.zh.md §5.6).
const (
	ScopeBoxUse      = "box:use"
	ScopeBrowserUse  = "browser:use"
	ScopeBrowserCDP  = "browser:cdp"
	ScopeBrowserView = "browser:view"
	ScopeSearchUse   = "search:use"
	ScopeToolsetUse  = "toolset:use"
	ScopeAgentUse    = "agent:use"
)

// Action is a Cedar action. The scope each one needs is fixed in
// internal/authz and is the same for every entrance.
type Action string

const (
	ActionBoxCreate Action = "box:create"
	ActionBoxStop   Action = "box:stop"
	ActionBoxExec   Action = "box:exec"
	ActionBoxFiles  Action = "box:files"
	ActionBoxShell  Action = "box:shell"
	ActionBoxExport Action = "box:export"
	// ActionBoxPort is reaching a port inside a box through the sandbox domain.
	ActionBoxPort Action = "box:port"

	ActionBrowserStart   Action = "browser:start"
	ActionBrowserStop    Action = "browser:stop"
	ActionBrowserProfile Action = "browser:profile"
	// ActionBrowserAutomate is a CDP connection through agentbox's proxy.
	ActionBrowserAutomate Action = "browser:automate"
	// ActionBrowserDirect is the direct AWS CDP address. Off unless the
	// environment turns it on and policy permits it.
	ActionBrowserDirect  Action = "browser:direct"
	ActionBrowserView    Action = "browser:view"
	ActionBrowserControl Action = "browser:control"

	ActionSearchQuery Action = "search:query"
	ActionToolsetCall Action = "toolset:call"
	ActionAgentInvoke Action = "agent:invoke"
)

// Resource types of the Cedar schema.
const (
	// ResourceEnvironment is a box or browser environment. For an existing
	// box or browser the environment is the one in its creation record.
	ResourceEnvironment = "Environment"
	ResourceSearch      = "Search"
	ResourceToolset     = "Toolset"
	ResourceAgent       = "Agent"
)

// Resource is what an action is checked against: Type::"ID" in Cedar.
type Resource struct {
	Type string
	ID   string
	// Ref is the id of the concrete box or browser, for the audit record. It
	// plays no part in the decision.
	Ref string
}

// Environment is the policy resource of a box or browser environment.
func Environment(name, ref string) Resource {
	return Resource{Type: ResourceEnvironment, ID: name, Ref: ref}
}

// Authorizer decides whether a principal may perform an action. Default deny,
// forbid wins. A missing scope denies even when policy permits.
type Authorizer interface {
	// Check decides, writes the audit record of the decision, and returns nil
	// or a Forbidden error. Every entrance calls it on every call, including
	// a tools/call for a tool that tools/list did not show.
	Check(ctx context.Context, p *Principal, action Action, res Resource) error
	// Allowed is the same decision without an audit record. It is for
	// filtering what is listed, never for letting a call through.
	Allowed(ctx context.Context, p *Principal, action Action, res Resource) bool
}
