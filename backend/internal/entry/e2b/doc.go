// Package e2b is the E2B compatibility layer of agentbox: a declared subset
// of the E2B control plane, so that the official E2B SDKs, and the agent
// frameworks that embed them, can use agentbox boxes by setting only
// E2B_DOMAIN to the sandbox domain (docs/e2b-compat-evaluation.zh.md).
//
// It is not the primary protocol and is off by default (config e2b.enabled).
// The subset is the list Routes, rendered to docs/e2b-subset.md; every other
// route answers 501.
//
// Identity follows the rules of the rest of agentbox: the principal comes
// from a verified JWT, applied by the identity middleware before this
// handler. BearerFromE2BHeaders lets a JWT arrive in the SDK's API key
// header; an E2B API key is never identity. A sandbox is a box of the
// principal: its id is the box id, and another principal's sandbox is 404.
//
// The data plane (envd at https://49983-<sandbox id>.<sandbox domain>, and
// the ports of a sandbox with a traffic token) is DataPlane. It authorizes
// each request with a per-sandbox bearer token (Tokens) that create and
// connect handed out, acts as the principal that obtained the token, and
// forwards to the daemon of the box through box.API.Daemon, which lets
// through the process and filesystem services, /files and /health and
// nothing else the daemon serves. A token is a capability for one sandbox
// and one purpose; it is never logged and never travels to the box.
package e2b
