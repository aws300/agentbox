package app

import "github.com/aws300/agentbox/backend/internal/core"

// OpenStore returns the state store New uses for cfg, for the administration
// subcommands of cmd/server. shared is false when it is process memory:
// whatever such a command writes then exists in that process only, and no
// server ever sees it.
//
//nolint:ireturn // which store it is depends on the configuration
func OpenStore(cfg *Config) (store core.Store, shared bool) {
	return newStore(cfg), cfg.Dependencies.Redis != nil
}
