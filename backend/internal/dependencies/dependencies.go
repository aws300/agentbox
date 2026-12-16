// Package dependencies wires the external dependencies that common-go
// initializes from DSNs in configs/config.yaml.
package dependencies

import (
	"github.com/ti/common-go/dependencies"
	"github.com/ti/common-go/dependencies/redis"
)

// Dependencies holds the external dependencies of the backend. The embedded
// marker makes config.Init create each field from the DSN under the key of its
// name in the `dependencies:` block. An optional field whose DSN is empty
// stays nil; a DSN that is present and cannot be used fails the start.
type Dependencies struct {
	dependencies.Dependency

	// Redis is the shared state of all replicas (resource records, quota
	// slots, one-time tickets, leases, revocations, rate limits), from the
	// "redis" DSN: redis://[:pass@]host:6379. It must be persistent and run
	// with maxmemory-policy noeviction. Absent: process memory, which is
	// only correct for a single replica.
	Redis *redis.Redis `required:"false"`
}
