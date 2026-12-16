package main

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
)

func TestSubcommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		args   []string
		sub    string
		rest   []string
		config string
	}{
		// The server, exactly as before.
		{name: "no arguments"},
		{name: "config flag only", args: []string{"-c", "/etc/agentbox/config.yaml"}},
		{name: "config flag with =", args: []string{"--c=/etc/agentbox/config.yaml"}},
		{name: "another flag", args: []string{"-x", "revoke-token"}},
		{name: "config flag without a value", args: []string{"-c"}},

		{name: "subcommand", args: []string{"revoke-token", "--issuer", "a", "--jti", "b"},
			sub: "revoke-token", rest: []string{"--issuer", "a", "--jti", "b"}},
		{name: "config then subcommand", args: []string{"-c", "x.yaml", "revoke-subject", "--ttl", "1h"},
			sub: "revoke-subject", rest: []string{"--ttl", "1h"}, config: "x.yaml"},
		{name: "config with = then subcommand", args: []string{"-c=x.yaml", "revoke-token"},
			sub: "revoke-token", rest: []string{}, config: "x.yaml"},
		{name: "a name that is no subcommand is still one", args: []string{"revoke"}, sub: "revoke", rest: []string{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sub, rest, cfg, ok := subcommand(tc.args)
			if ok != (tc.sub != "") || sub != tc.sub || !slices.Equal(rest, tc.rest) || cfg != tc.config {
				t.Fatalf("subcommand(%q) = %q, %q, %q, %v", tc.args, sub, rest, cfg, ok)
			}
		})
	}
}

// Mistakes in the usage end the command before any configuration is read.
func TestRunAdminUsageErrors(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"unknown subcommand": {"revoke"},
		"missing flags":      {"revoke-token"},
		"missing ttl":        {"revoke-subject", "--issuer", "a", "--partition", "p", "--subject", "s"},
	} {
		var out, errOut bytes.Buffer

		code := runAdmin(context.Background(), args[0], args[1:], "/nonexistent/config.yaml", &out, &errOut)
		if code != exitUsage || out.Len() != 0 || !strings.Contains(errOut.String(), "server: ") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", name, code, out.String(), errOut.String())
		}
	}

	var out, errOut bytes.Buffer

	if code := runAdmin(context.Background(), "revoke-token", []string{"-h"}, "", &out, &errOut); code != 0 ||
		!strings.Contains(errOut.String(), "revoke-token") {
		t.Errorf("-h: exit %d, stderr %q", code, errOut.String())
	}
}
