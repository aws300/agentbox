package boxd

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"slices"
)

// Limits of POST /init.
const (
	maxInitBody    = 1 << 20
	maxEnvVars     = 256
	maxEnvVarValue = 128 << 10
)

// envName is the form of an environment variable name.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// initRequest is the part of envd's POST /init body boxd acts on
// (spec: reference/sources/e2b/spec/envd/envd.yaml, paths./init). Every
// other field of that body is accepted and ignored: boxd has one user and one
// workspace, keeps no access token (it authenticates nothing, see the
// package comment) and has nothing to thaw or to mount.
type initRequest struct {
	EnvVars map[string]string `json:"envVars"`
}

// handleInit is POST /init: it adds the given variables to the environment
// of every process and shell started afterwards, and answers 204 as envd
// does. It is repeatable; a later call overrides the variables it names and
// keeps the others.
//
// In E2B this operation belongs to the orchestrator and is never reachable
// from outside. The same holds here: agentbox calls it when it creates a box
// and its E2B data plane does not forward it.
func (d *Daemon) handleInit(w http.ResponseWriter, r *http.Request) {
	var req initRequest

	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxInitBody)).Decode(&req)
	if err != nil {
		fileError(w, http.StatusBadRequest, "invalid body")

		return
	}

	if len(req.EnvVars) > maxEnvVars {
		fileError(w, http.StatusBadRequest, "too many environment variables")

		return
	}

	for k, v := range req.EnvVars {
		if !envName.MatchString(k) || len(v) > maxEnvVarValue {
			fileError(w, http.StatusBadRequest, "invalid environment variable")

			return
		}
	}

	d.mu.Lock()

	if d.env == nil {
		d.env = map[string]string{}
	}

	for k, v := range req.EnvVars {
		d.env[k] = v
	}

	d.mu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

// environ is the environment of a new process: the daemon's own, then the
// variables of POST /init in a stable order.
func (d *Daemon) environ() []string {
	env := os.Environ()

	d.mu.Lock()
	defer d.mu.Unlock()

	names := make([]string, 0, len(d.env))
	for k := range d.env {
		names = append(names, k)
	}

	slices.Sort(names)

	for _, k := range names {
		env = append(env, k+"="+d.env[k])
	}

	return env
}
