package config_test

import (
	"testing"

	"github.com/aws300/agentbox/backend/internal/config"
)

// The example file shipped in configs/ must stay loadable.
func TestExampleConfigLoads(t *testing.T) {
	t.Parallel()

	cfg, err := config.Load("../../configs/agentbox.yaml")
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := cfg.Environment("code"); !ok {
		t.Fatal(`the example has no "code" environment`)
	}
}

func TestUnknownKeyIsAnError(t *testing.T) {
	t.Parallel()

	_, err := config.Parse([]byte("server: {public_url: https://a.example, pubic: 1}\n"))
	if err == nil {
		t.Fatal("an unknown key must be rejected")
	}
}

// The desktop tools carry a screenshot on a command's output, which only the
// boxd daemon delivers whole.
func TestDesktopNeedsBoxd(t *testing.T) {
	t.Parallel()

	cfg, err := config.Load("../../configs/agentbox.yaml")
	if err != nil {
		t.Fatal(err)
	}

	cfg.Environments = append(cfg.Environments, config.Environment{
		Name: "desktop", Backend: config.BackendRuntime,
		Runtime: config.RuntimeEnv{ARN: "arn:x", Desktop: true},
	})

	if cfg.Validate() == nil {
		t.Fatal("a desktop environment without the boxd daemon was accepted")
	}

	rt := &cfg.Environments[len(cfg.Environments)-1].Runtime
	rt.Daemon, rt.DaemonPort, rt.AllowedPorts = "boxd", 8000, []int{8000}

	err = cfg.Validate()
	if err != nil {
		t.Fatal(err)
	}
}
