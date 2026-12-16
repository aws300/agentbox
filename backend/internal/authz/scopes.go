package authz

import "github.com/aws300/agentbox/backend/internal/core"

// rule is what one action needs before policy is consulted: the scope the
// access token must carry and the type of resource the action applies to.
type rule struct {
	scope    string
	resource string
}

// table is the scope table of docs/architecture.zh.md §5.6. It is fixed in
// code, the same for every entrance, and not configurable: an administrator
// narrows access with policy, never by remapping scopes. An action that is
// not listed here is denied.
var table = map[core.Action]rule{
	core.ActionBoxCreate: {core.ScopeBoxUse, core.ResourceEnvironment},
	core.ActionBoxStop:   {core.ScopeBoxUse, core.ResourceEnvironment},
	core.ActionBoxExec:   {core.ScopeBoxUse, core.ResourceEnvironment},
	core.ActionBoxFiles:  {core.ScopeBoxUse, core.ResourceEnvironment},
	core.ActionBoxShell:  {core.ScopeBoxUse, core.ResourceEnvironment},
	core.ActionBoxExport: {core.ScopeBoxUse, core.ResourceEnvironment},
	core.ActionBoxPort:   {core.ScopeBoxUse, core.ResourceEnvironment},

	core.ActionBrowserStart:   {core.ScopeBrowserUse, core.ResourceEnvironment},
	core.ActionBrowserStop:    {core.ScopeBrowserUse, core.ResourceEnvironment},
	core.ActionBrowserProfile: {core.ScopeBrowserUse, core.ResourceEnvironment},

	core.ActionBrowserAutomate: {core.ScopeBrowserCDP, core.ResourceEnvironment},
	core.ActionBrowserDirect:   {core.ScopeBrowserCDP, core.ResourceEnvironment},

	core.ActionBrowserView:    {core.ScopeBrowserView, core.ResourceEnvironment},
	core.ActionBrowserControl: {core.ScopeBrowserView, core.ResourceEnvironment},

	core.ActionSearchQuery: {core.ScopeSearchUse, core.ResourceSearch},
	core.ActionToolsetCall: {core.ScopeToolsetUse, core.ResourceToolset},
	core.ActionAgentInvoke: {core.ScopeAgentUse, core.ResourceAgent},
}

// RequiredScope returns the scope an action needs. ok is false for an action
// that is not in the table; such an action is always denied.
func RequiredScope(action core.Action) (scope string, ok bool) {
	r, ok := table[action]

	return r.scope, ok
}
