package config

import (
	"errors"
	"fmt"
)

// Agent is an AgentCore Harness reached through agentbox
// (docs/architecture.zh.md §6.5).
type Agent struct {
	// Name is what requests and policies refer to: Agent::"<name>".
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// HarnessARN of the harness.
	HarnessARN string `yaml:"harness_arn"`
	// Auth is the harness's inbound authentication: "jwt" (default: it
	// trusts the relay issuer) or "iam".
	Auth string `yaml:"auth"`
	// Audience is the aud of the relay token when Auth is jwt.
	Audience string `yaml:"audience"`
	// Skills are shown on the A2A agent card.
	Skills []AgentSkill `yaml:"skills"`
}

// AgentSkill is an entry of the A2A agent card.
type AgentSkill struct {
	ID          string   `yaml:"id"`
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Tags        []string `yaml:"tags"`
}

// AuthIAM is the value of Agent.Auth for a harness with IAM inbound
// authentication. Anything else is the default, a JWT authorizer.
const AuthIAM = "iam"

// Agent returns the agent with the given name.
func (c *Config) Agent(name string) (*Agent, bool) {
	for i := range c.Agents {
		if c.Agents[i].Name == name {
			return &c.Agents[i], true
		}
	}

	return nil, false
}

func validateAgents(agents []Agent) error {
	var errs []error

	seen := map[string]bool{}

	for i := range agents {
		a := &agents[i]
		at := fmt.Sprintf("agents[%d]", i)

		if a.Name == "" || seen[a.Name] {
			errs = append(errs, fmt.Errorf("%s.name %q must be set and unique", at, a.Name))
		} else if !resourceName.MatchString(a.Name) {
			errs = append(errs, fmt.Errorf("%s.name %q: lower-case letters, digits and hyphens, at most 63", at, a.Name))
		}

		seen[a.Name] = true

		if a.HarnessARN == "" {
			errs = append(errs, fmt.Errorf("%s.harness_arn is required", at))
		}

		switch a.Auth {
		case "", "jwt":
			if a.Audience == "" {
				errs = append(errs, fmt.Errorf("%s.audience is required when auth is jwt", at))
			}
		case AuthIAM:
		default:
			errs = append(errs, fmt.Errorf("%s.auth: jwt or iam", at))
		}
	}

	return errors.Join(errs...)
}
