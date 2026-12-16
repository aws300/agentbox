// Default policy of agentbox (docs/architecture.zh.md §5.6).
//
// How a call is decided:
//   1. The access token must carry the scope of the action (box:use, browser:use, browser:cdp,
//      browser:view, search:use, toolset:use, agent:use). That table is fixed in agentbox;
//      nothing in this file can grant an action whose scope is missing.
//   2. These policies. Default deny; a forbid wins over every permit.
//
// What a policy can read:
//   principal            Principal::"<opaque owner key>"
//   principal.kind       "user", "delegated" (an agent acting for a user) or "workload"
//   principal.issuer     the name of the issuer in agentbox.yaml
//   principal.getTag(n)  a claim mapped under issuers[].attributes; test principal.hasTag(n) first
//   action               Action::"box:create" | "box:stop" | "box:exec" | "box:files" |
//                        "box:shell" | "box:export" | "box:port" | "browser:start" |
//                        "browser:stop" | "browser:profile" | "browser:automate" |
//                        "browser:direct" | "browser:view" | "browser:control" |
//                        "search:query" | "toolset:call" | "agent:invoke"
//   resource             Environment::"<name>", Toolset::"<name>", Agent::"<name>", Search::"web"
//
// @id names a policy in the audit log. A misspelt action or entity type fails startup.
// More patterns: examples.cedar.example.

// Anyone whose token has box:use may use the default environment: create and stop boxes, run
// code and read or write files. Interactive shells, exports and ports inside a box are not
// granted here.
@id("default-box")
permit (
  principal,
  action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
  resource == Environment::"code"
);

// The default browser: start, stop, manage the profile, automate over agentbox's CDP proxy,
// open the Live View and switch control between the person and the agent.
@id("default-browser")
permit (
  principal,
  action in
    [Action::"browser:start",
     Action::"browser:stop",
     Action::"browser:profile",
     Action::"browser:automate",
     Action::"browser:view",
     Action::"browser:control"],
  resource == Environment::"browser"
);

// Web search.
@id("default-search")
permit (principal, action == Action::"search:query", resource);

// Nobody gets the direct AWS CDP address, whatever else is permitted.
@id("no-direct-cdp")
forbid (principal, action == Action::"browser:direct", resource);
