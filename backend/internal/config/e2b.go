package config

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// E2B configures the E2B compatibility layer (docs/e2b-compat-evaluation.zh.md).
// It is a declared subset, not the primary protocol: anything outside the
// subset answers 501. The routes of the subset are listed in
// docs/e2b-subset.md.
type E2B struct {
	// Enabled turns the layer on. Off by default.
	Enabled bool `yaml:"enabled"`
	// Templates maps E2B template ids to environment names. A template that
	// is not listed does not exist. Only runtime environments whose daemon is
	// "boxd" can be a target: the E2B data plane is the envd interface,
	// which only those images serve (docs/e2b-compat-evaluation.zh.md §6.2).
	Templates map[string]string `yaml:"templates"`
	// EnvdVersion is the version of the envd interface the images of the
	// target environments serve, reported to the SDK as envdVersion. The SDK
	// enables features by this version, so it must be what the image really
	// serves. Required when enabled; at least 0.1.0, below which the SDK
	// kills the sandbox it just created
	// (reference/sources/e2b/js-sdk/sandbox_sandboxApi.ts, createSandbox).
	// For images built from images/base (boxd 0.3.0) use "0.5.7": the SDKs
	// then use the stdin flag, closing stdin, the default user and
	// octet-stream uploads, which boxd serves, and not file metadata or the
	// newer watchers, which it does not
	// (reference/sources/e2b/js-sdk/envd_versions.ts).
	EnvdVersion string `yaml:"envd_version"`
	// Issuers are the names of the issuers whose principals may use the
	// layer. Empty: every registered issuer. The layer hands out per-sandbox
	// bearer tokens, which is weaker than a JWT per request, so an operator
	// can keep it to some issuers (docs/e2b-compat-evaluation.zh.md §7.2).
	Issuers []string `yaml:"issuers"`
	// CPUCount, MemoryMB and DiskSizeMB are what sandbox details report.
	// They are informational: the size of a box is a property of its
	// environment and cannot be chosen per sandbox. Defaults 2 and 8192 (the
	// Runtime default, docs/architecture.zh.md §6.1) and 0 (not reported).
	CPUCount   int `yaml:"cpu_count"`
	MemoryMB   int `yaml:"memory_mb"`
	DiskSizeMB int `yaml:"disk_size_mb"`
}

// Defaults of the reported sandbox size.
const (
	defaultE2BCPUCount = 2
	defaultE2BMemoryMB = 8192
)

// ReportedCPUCount is CPUCount or its default.
func (e *E2B) ReportedCPUCount() int {
	if e.CPUCount > 0 {
		return e.CPUCount
	}

	return defaultE2BCPUCount
}

// ReportedMemoryMB is MemoryMB or its default.
func (e *E2B) ReportedMemoryMB() int {
	if e.MemoryMB > 0 {
		return e.MemoryMB
	}

	return defaultE2BMemoryMB
}

// IssuerAllowed reports whether principals of the named issuer may use the
// layer.
func (e *E2B) IssuerAllowed(issuerName string) bool {
	return len(e.Issuers) == 0 || slices.Contains(e.Issuers, issuerName)
}

func (e *E2B) validate() error {
	if !e.Enabled {
		return nil
	}

	var errs []error

	if len(e.Templates) == 0 {
		errs = append(errs, errors.New("e2b.templates is required when e2b is enabled"))
	}

	for id, env := range e.Templates {
		if id == "" || env == "" {
			errs = append(errs, fmt.Errorf("e2b.templates: %q -> %q: both must be set", id, env))
		}
	}

	if !versionAtLeast(e.EnvdVersion, 0, 1, 0) {
		errs = append(errs, fmt.Errorf(
			"e2b.envd_version %q must be a version x.y.z of at least 0.1.0", e.EnvdVersion))
	}

	if e.CPUCount < 0 || (e.MemoryMB != 0 && e.MemoryMB < 128) || e.DiskSizeMB < 0 {
		errs = append(errs, errors.New("e2b: cpu_count >= 1, memory_mb >= 128 and disk_size_mb >= 0 when set"))
	}

	return errors.Join(errs...)
}

// CheckReferences checks what validate cannot see from this section alone:
// that every template names a runtime environment whose daemon serves envd,
// and that the sandbox domain the data plane lives on is set. Config.Validate
// should call it; the E2B handler also refuses a template that fails it.
func (e *E2B) CheckReferences(c *Config) error {
	if !e.Enabled {
		return nil
	}

	var errs []error

	// The E2B SDK builds <port>-<id>.<domain> itself, so the suffix form of
	// sandbox host names cannot serve it.
	if c.Server.SandboxDomain == "" {
		if c.Server.SandboxSuffix != "" {
			errs = append(errs, errors.New(
				"e2b: server.sandbox_domain is required when e2b is enabled; server.sandbox_suffix cannot serve the E2B SDK"))
		} else {
			errs = append(errs, errors.New("e2b: server.sandbox_domain is required when e2b is enabled"))
		}
	}

	for id, name := range e.Templates {
		env, ok := c.Environment(name)
		if !ok || !E2BTarget(env) {
			errs = append(errs, fmt.Errorf(
				"e2b.templates[%q]: %q must be a runtime environment with daemon boxd", id, name))
		}
	}

	return errors.Join(errs...)
}

// E2BTarget reports whether env can back an E2B template: a Runtime v2
// environment whose image serves the envd interface.
func E2BTarget(env *Environment) bool {
	return env != nil && env.Backend == BackendRuntime && env.Runtime.Daemon == "boxd"
}

// versionAtLeast reports whether v is "x.y.z" (an optional pre-release or
// build suffix is ignored) and at least major.minor.patch.
func versionAtLeast(v string, major, minor, patch int) bool {
	core, _, _ := strings.Cut(v, "-")
	core, _, _ = strings.Cut(core, "+")

	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}

	nums := make([]int, 3)

	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return false
		}

		nums[i] = n
	}

	want := []int{major, minor, patch}
	for i := range nums {
		if nums[i] != want[i] {
			return nums[i] > want[i]
		}
	}

	return true
}
