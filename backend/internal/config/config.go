// Package config is the declarative configuration of agentbox: which issuers
// are trusted and how their claims are used, which environments, toolsets and
// agents exist, the quotas, the relay signer and the AWS roles. An
// administrator ships it with the Helm release; nothing in it can be set by a
// request (docs/architecture.zh.md §9.1).
//
// It is one YAML file, separate from the listener configuration that
// common-go reads (configs/config.yaml): configs/agentbox.yaml, or the path in
// AGENTBOX_CONFIG. Unknown keys are an error, so a typo cannot silently turn a
// restriction off.
//
// One file per section. A section's Validate reports every problem it can
// find; Load joins them.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// EnvPath names the environment variable holding the path of the file.
const EnvPath = "AGENTBOX_CONFIG"

// DefaultPath is used when EnvPath is not set.
const DefaultPath = "configs/agentbox.yaml"

// Config is the whole file.
type Config struct {
	// Server is what agentbox is called from outside.
	Server Server `yaml:"server"`
	// Issuers are the trusted authorization servers and their claim mappings.
	Issuers []Issuer `yaml:"issuers"`
	// Policy is where the Cedar policies are.
	Policy Policy `yaml:"policy"`
	// Relay is the signer of hop tokens.
	Relay Relay `yaml:"relay"`
	// AWS is the region and the roles agentbox assumes.
	AWS AWS `yaml:"aws"`
	// Environments are the box and browser environments, by name.
	Environments []Environment `yaml:"environments"`
	// Search configures web search.
	Search Search `yaml:"search"`
	// Toolsets are the AgentCore Gateways, by name.
	Toolsets []Toolset `yaml:"toolsets"`
	// Agents are the AgentCore Harnesses, by name.
	Agents []Agent `yaml:"agents"`
	// Quotas are the limits per quota key.
	Quotas Quotas `yaml:"quotas"`
	// E2B configures the E2B compatibility layer. Off by default.
	E2B E2B `yaml:"e2b"`
}

// Load reads and validates the file at path ("" means EnvPath, then
// DefaultPath).
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv(EnvPath)
	}

	if path == "" {
		path = DefaultPath
	}

	raw, err := os.ReadFile(path) //nolint:gosec // the path is the operator's
	if err != nil {
		return nil, fmt.Errorf("agentbox config: %w", err)
	}

	return Parse(raw)
}

// Parse decodes and validates a configuration document.
func Parse(raw []byte) (*Config, error) {
	var cfg Config

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)

	err := dec.Decode(&cfg)
	if err != nil {
		return nil, fmt.Errorf("agentbox config: %w", err)
	}

	err = cfg.Validate()
	if err != nil {
		return nil, fmt.Errorf("agentbox config: %w", err)
	}

	return &cfg, nil
}

// Validate checks every section and the references between them.
func (c *Config) Validate() error {
	// The one default that needs another section: a workspace's region.
	for i := range c.Environments {
		c.Environments[i].Workspace.applyDefaults(c.AWS.Region)
	}

	errs := []error{
		c.Server.validate(),
		validateIssuers(c.Issuers),
		c.Policy.validate(),
		c.Relay.validate(),
		c.AWS.validate(),
		validateEnvironments(c.Environments),
		c.Search.validate(),
		validateToolsets(c.Toolsets),
		validateAgents(c.Agents),
		c.Quotas.validate(),
		c.E2B.validate(),
		c.E2B.CheckReferences(c),
	}

	return errors.Join(errs...)
}

// Environment returns the environment with the given name.
func (c *Config) Environment(name string) (*Environment, bool) {
	for i := range c.Environments {
		if c.Environments[i].Name == name {
			return &c.Environments[i], true
		}
	}

	return nil, false
}

// Duration is a time.Duration written as "90s", "15m", "8h".
type Duration time.Duration

// UnmarshalYAML parses a duration string.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string

	err := node.Decode(&s)
	if err != nil {
		return fmt.Errorf("line %d: a duration is a string such as \"15m\"", node.Line)
	}

	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}

	*d = Duration(v)

	return nil
}

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Or returns the value, or def when it is zero.
func (d Duration) Or(def time.Duration) time.Duration {
	if d == 0 {
		return def
	}

	return time.Duration(d)
}
