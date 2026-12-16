// Package dependencies wires the external dependencies of the viewer backend.
package dependencies

import (
	"github.com/ti/common-go/dependencies"
	"github.com/ti/common-go/dependencies/oidc"
	"github.com/ti/common-go/dependencies/redis"
)

// Dependencies holds the external dependencies of the viewer backend. The
// embedded dependencies.Dependency marker enables automatic initialization
// via common-go's config.Init: each field is created from the DSN under the
// key of its name in the `dependencies:` block. An optional field whose DSN
// is absent or empty stays nil; a DSN that is present and cannot be used
// fails config.Init, and with it the start of the process.
type Dependencies struct {
	dependencies.Dependency

	// Auth is the viewer's OIDC client at the organisation's authorization
	// server, from the "auth" DSN:
	//
	//	oidc://clientID:clientSecret@issuer_host[/path]?scope=...&<claim>=<values>
	//
	// Absent: nobody can sign in and every view method refuses. The viewer
	// has no guest mode.
	Auth *oidc.Provider `required:"false"`

	// Redis holds the rate-limit buckets of apis.rateLimit, from the "redis"
	// DSN: redis://[:pass@]host:6379. With it the limits hold across
	// replicas. Absent: buckets are kept in process memory.
	Redis *redis.Redis `required:"false"`
}
