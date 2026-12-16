// Package core holds the contracts every other package of agentbox is written
// against: the verified principal, the authorization and audit interfaces, the
// state store, the two ways identity is carried downstream (relay tokens and
// tagged AWS sessions), the error model, and the shape of an MCP tool.
//
// It has no implementation of its own and imports nothing from this module, so
// that each capability (internal/tools/*) and each entrance (internal/entry/*)
// depends on core only and never on a sibling.
//
// The design it encodes is docs/architecture.zh.md. The invariants are in
// AGENTS.md, "Hard rules"; the ones this package makes structural:
//
//   - Identity exists only as a *Principal produced by token verification and
//     carried in the context. No function here takes a user, tenant or
//     organisation argument.
//   - Every stored resource is addressed by (owner key, id). There is no lookup
//     by id alone outside the background reaper.
//   - The inbound token is not part of Principal, so it cannot be forwarded.
package core
