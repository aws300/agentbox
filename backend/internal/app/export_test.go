package app

import (
	"github.com/aws300/agentbox/backend/internal/tools/box"
	"github.com/aws300/agentbox/backend/internal/tools/box/runtime"
)

// SetRuntimeOptions adds options to the Runtime v2 backend of the servers
// built afterwards, for tests that run the boxd mode against a local daemon.
func SetRuntimeOptions(opts ...runtime.Option) { runtimeOptions = opts }

// SetBoxHandlerOptions sets the options added to the BoxService handler.
func SetBoxHandlerOptions(opts ...box.HandlerOption) { boxHandlerOptions = opts }
