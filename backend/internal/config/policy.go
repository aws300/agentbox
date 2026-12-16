package config

import (
	"errors"
	"fmt"
	"strings"
)

// Policy locates the Cedar policies (docs/architecture.zh.md §5.6).
type Policy struct {
	// Files are Cedar policy files, read at startup, in order. Paths are
	// relative to the working directory. A file that is missing or does not
	// parse, or a policy that names an unknown action or entity type, fails
	// startup. A policy is named in the audit log by its @id annotation, or
	// else by "<file name>#<position in the file>".
	Files []string `yaml:"files"`
	// Inline is Cedar policy text, for small deployments and tests. It is
	// added to the policies of Files.
	Inline string `yaml:"inline"`
}

func (p *Policy) validate() error {
	if len(p.Files) == 0 && strings.TrimSpace(p.Inline) == "" {
		return errors.New("policy: files or inline is required; with no policy every call is denied")
	}

	for i, f := range p.Files {
		if strings.TrimSpace(f) == "" {
			return fmt.Errorf("policy.files[%d] is empty", i)
		}
	}

	return nil
}
