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
