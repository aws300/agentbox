// Nobody gets the direct AWS CDP address of a browser; everyone goes through agentbox's CDP
// proxy, which checks the caller on every connection and can cut it off.
//
// default.cedar already contains this rule as "no-direct-cdp". Keep it (or this file) in any
// policy set you write yourself: a direct address works for whoever holds it until it expires.
// The policy id differs from the default's so that both files can be loaded together.
@id("example-forbid-direct-cdp")
forbid (principal, action == Action::"browser:direct", resource);
