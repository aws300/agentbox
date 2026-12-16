#!/usr/bin/env bash
# check-chart-config.sh: render the chart with each values file given (default: the examples)
# and parse the rendered agentbox.yaml with the backend's own loader (internal/config), so a
# chart value that agentbox would reject at startup fails here instead. A sandbox route of the
# suffix form is checked as well: its Host expression must accept the hosts the backend builds
# for a box and nothing else. The Cedar policies of the chart (agentbox.policies and
# policy.inline) are loaded with the backend's policy engine, which refuses a policy that does
# not parse or names an unknown action or entity type.
#
# Usage: scripts/check-chart-config.sh [values.yaml ...]
# Needs helm and go. Writes a temporary test package under backend/internal and removes it.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [ $# -eq 0 ]; then
  set -- "$ROOT"/charts/examples/values-*.yaml
fi

work="$(mktemp -d)"
pkg="$ROOT/backend/internal/zz_chartcheck_$$"
trap 'rm -rf "$work" "$pkg"' EXIT

i=0
for values in "$@"; do
  i=$((i + 1))
  helm template agentbox "$ROOT/charts" --namespace agentbox -f "$values" > "$work/$i.yaml"
  printf '%s\t%s\n' "$work/$i.yaml" "$values" >> "$work/list"
done

mkdir -p "$pkg"
cat > "$pkg/chart_test.go" <<'EOF'
package chartcheck

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/aws300/agentbox/backend/internal/authz"
	"github.com/aws300/agentbox/backend/internal/config"
)

// checkSandboxRoute: with server.sandbox_suffix the sandbox route shares a wildcard hostname with
// other applications and selects box traffic by one Host expression. It must match every host
// the backend builds for a box, with and without a port, and no other host.
func checkSandboxRoute(t *testing.T, values string, cfg *config.Config, exprs []string) {
	t.Helper()
	suffix := cfg.Server.SandboxSuffix
	if suffix == "" {
		if len(exprs) != 0 {
			t.Errorf("%s: a route matches the Host header by expression without server.sandbox_suffix", values)
		}
		return
	}
	if len(exprs) != 1 {
		t.Fatalf("%s: want exactly one Host expression on the sandbox route, have %d", values, len(exprs))
	}
	re, err := regexp.Compile(exprs[0])
	if err != nil {
		t.Fatalf("%s: %v", values, err)
	}
	if !strings.HasPrefix(exprs[0], "^") || !strings.HasSuffix(exprs[0], "$") {
		t.Errorf("%s: the Host expression %q is not anchored at both ends", values, exprs[0])
	}
	hosts := cfg.Server.SandboxHosts()
	id := strings.Repeat("0123456789abcdef", 2)
	parent := suffix[strings.Index(suffix, ".")+1:]
	box := hosts.Format(8080, id)
	for _, h := range []string{box, box + ":443", hosts.Format(1, id), hosts.Format(65535, id)} {
		if !re.MatchString(h) {
			t.Errorf("%s: the Host expression does not match the box host %q", values, h)
		}
		if _, _, ok := hosts.Parse(h); !ok {
			t.Errorf("%s: the backend does not parse %q", values, h)
		}
	}
	for _, h := range []string{
		parent, "www." + parent, "account." + parent, strings.TrimPrefix(suffix, "-"),
		"x" + suffix, id + suffix, "8080-" + id[:31] + suffix, "8080-" + id + "0" + suffix,
		"8080-" + strings.ToUpper(id) + suffix, "08080-" + id + suffix, "123456-" + id + suffix,
		"a8080-" + id + suffix, "a.8080-" + id + suffix, box + ".evil.example", box + ".",
		box + ":", box + ":80x", box + "/", "8080-" + id + strings.ReplaceAll(suffix, ".", "x"),
		"evil.example/" + box, box + "\nx",
	} {
		if re.MatchString(h) {
			t.Errorf("%s: the Host expression matches %q, which is not a box host", values, h)
		}
	}
}

// checkPolicies loads the rendered policy files and policy.inline with the backend's engine.
// The files are mounted at /etc/agentbox/policies in the pod; here they are written to a
// temporary directory under the same names.
func checkPolicies(t *testing.T, values string, cfg *config.Config, policies map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for i, f := range cfg.Policy.Files {
		name := filepath.Base(f)
		text, ok := policies[name]
		if !ok {
			t.Errorf("%s: policy.files names %s, which the chart does not render", values, f)
			continue
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.Policy.Files[i] = path
	}
	if _, err := authz.New(cfg, nil); err != nil {
		t.Errorf("%s: policies: %v", values, err)
	}
}

func TestRenderedConfig(t *testing.T) {
	list, err := os.Open(os.Getenv("CHART_RENDER_LIST"))
	if err != nil {
		t.Fatal(err)
	}
	defer list.Close()

	sc := bufio.NewScanner(list)
	for sc.Scan() {
		rendered, values, _ := strings.Cut(sc.Text(), "\t")
		raw, err := os.ReadFile(rendered)
		if err != nil {
			t.Fatal(err)
		}

		found := false
		var cfgs []*config.Config
		var hostExprs []string
		policies := map[string]string{}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		for {
			var doc struct {
				Kind string            `yaml:"kind"`
				Data map[string]string `yaml:"data"`
				Spec struct {
					Rules []struct {
						Matches []struct {
							Headers []struct {
								Name  string `yaml:"name"`
								Type  string `yaml:"type"`
								Value string `yaml:"value"`
							} `yaml:"headers"`
						} `yaml:"matches"`
					} `yaml:"rules"`
				} `yaml:"spec"`
			}
			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", values, err)
			}
			if doc.Kind == "HTTPRoute" {
				for _, r := range doc.Spec.Rules {
					for _, m := range r.Matches {
						for _, h := range m.Headers {
							if strings.EqualFold(h.Name, "Host") && h.Type == "RegularExpression" {
								hostExprs = append(hostExprs, h.Value)
							}
						}
					}
				}
			}
			for name, text := range doc.Data {
				if doc.Kind == "ConfigMap" && strings.HasSuffix(name, ".cedar") {
					policies[name] = text
				}
			}
			text, ok := doc.Data["agentbox.yaml"]
			if !ok {
				continue
			}
			found = true
			cfg, err := config.Parse([]byte(text))
			if err != nil {
				t.Errorf("%s: %v", values, err)
				continue
			}
			if err := cfg.E2B.CheckReferences(cfg); err != nil {
				t.Errorf("%s: %v", values, err)
			}
			cfgs = append(cfgs, cfg)
		}
		if !found {
			t.Errorf("%s: no agentbox.yaml rendered", values)
		}
		for _, cfg := range cfgs {
			checkSandboxRoute(t, values, cfg, hostExprs)
			checkPolicies(t, values, cfg, policies)
		}
	}
}
EOF

cd "$ROOT/backend"
CHART_RENDER_LIST="$work/list" go test -count=1 "./internal/$(basename "$pkg")/"
