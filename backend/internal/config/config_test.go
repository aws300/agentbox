package config_test

import (
	"strings"
	"testing"
	"time"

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

// workspaceConfig is the example configuration with an environment "mnt"
// whose workspace is ws.
func workspaceConfig(t *testing.T, ws config.WorkspaceEnv) *config.Config {
	t.Helper()

	cfg, err := config.Load("../../configs/agentbox.yaml")
	if err != nil {
		t.Fatal(err)
	}

	cfg.Environments = append(cfg.Environments, config.Environment{
		Name: "mnt", Backend: config.BackendRuntime,
		Runtime:   config.RuntimeEnv{ARN: "arn:x", Daemon: "boxd", DaemonPort: 8000, AllowedPorts: []int{8000}},
		Workspace: ws,
	})

	return cfg
}

func validWorkspace() config.WorkspaceEnv {
	return config.WorkspaceEnv{
		Enabled: true, FileSystemID: "fs-0123456789abcdef0",
		MountRoleARN: "arn:aws:iam::000000000000:role/agentbox-workspace-mount",
		GrantIssuers: []config.GrantIssuer{{
			Issuer: "https://caller.example.com", JWKSURI: "https://callerapi.example.com/.well-known/jwks.json",
			Audience: "https://agentbox.example.com",
		}},
	}
}

// A workspace is off unless it is turned on, and turned on it must name
// everything a grant is checked against.
func TestWorkspaceConfig(t *testing.T) {
	t.Parallel()

	// Off: nothing else of it is looked at.
	if err := workspaceConfig(t, config.WorkspaceEnv{FileSystemID: "nonsense"}).Validate(); err != nil {
		t.Fatalf("a workspace that is off: %v", err)
	}

	cfg := workspaceConfig(t, validWorkspace())
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	ws := cfg.Environments[len(cfg.Environments)-1].Workspace
	if ws.Type != "efs" || ws.MountPath != "/workspace" || ws.Region != cfg.AWS.Region || ws.Account() != "000000000000" ||
		ws.FileSystemARN() != "arn:aws:elasticfilesystem:"+cfg.AWS.Region+":000000000000:file-system/fs-0123456789abcdef0" ||
		ws.Flush() != 120*time.Second || ws.Credentials() != time.Hour ||
		ws.MaxIdle() != 13*time.Minute || ws.MaxLifetime() != 8*time.Hour-4*time.Minute {
		t.Fatalf("defaults = %+v", ws)
	}

	bad := map[string]func(*config.Environment){
		"no file system":                func(e *config.Environment) { e.Workspace.FileSystemID = "" },
		"a file system that is not one": func(e *config.Environment) { e.Workspace.FileSystemID = "fs-XYZ,ro" },
		"no mount role":                 func(e *config.Environment) { e.Workspace.MountRoleARN = "" },
		"no grant issuer":               func(e *config.Environment) { e.Workspace.GrantIssuers = nil },
		"an issuer without audience":    func(e *config.Environment) { e.Workspace.GrantIssuers[0].Audience = "" },
		"a JWKS address over http": func(e *config.Environment) {
			e.Workspace.GrantIssuers[0].JWKSURI = "http://callerapi.example.com/.well-known/jwks.json"
		},
		"the same issuer twice": func(e *config.Environment) {
			e.Workspace.GrantIssuers = append(e.Workspace.GrantIssuers, e.Workspace.GrantIssuers[0])
		},
		"another type":                func(e *config.Environment) { e.Workspace.Type = "s3files" },
		"another mount path":          func(e *config.Environment) { e.Workspace.MountPath = "/data" },
		"a flush wait over 5 minutes": func(e *config.Environment) { e.Workspace.FlushTimeout = config.Duration(301 * time.Second) },
		"a grant lifetime over 300 s": func(e *config.Environment) { e.Workspace.GrantMaxLifetime = config.Duration(10 * time.Minute) },
		"credentials for 13 hours":    func(e *config.Environment) { e.Workspace.CredentialDuration = config.Duration(13 * time.Hour) },
		"a runtime idle limit too short to act before": func(e *config.Environment) {
			e.Workspace.RuntimeIdleTimeout = config.Duration(2 * time.Minute)
		},
		"the command mode":   func(e *config.Environment) { e.Runtime.Daemon = "command" },
		"a JWT runtime":      func(e *config.Environment) { e.Runtime.Auth = "jwt" },
		"a code interpreter": func(e *config.Environment) { e.Backend = config.BackendCodeInterpreter },
	}

	for name, change := range bad {
		cfg := workspaceConfig(t, validWorkspace())
		change(&cfg.Environments[len(cfg.Environments)-1])

		if cfg.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// As a document: the keys are the documented ones.
	_, err := config.Parse([]byte(`
server: {public_url: "https://agentbox.example.com"}
issuers: []
aws: {region: us-west-2, credential_mode: ambient}
environments:
  - name: mnt
    backend: runtime
    runtime: {arn: "arn:x", daemon: boxd, daemon_port: 8000, allowed_ports: [8000]}
    workspace:
      enabled: true
      type: efs
      file_system_id: fs-0123456789abcdef0
      region: us-west-2
      account_id: "000000000000"
      mount_role_arn: arn:aws:iam::000000000000:role/agentbox-workspace-mount
      mount_path: /workspace
      grant_issuers:
        - issuer: https://caller.example.com
          jwks_uri: https://callerapi.example.com/.well-known/jwks.json
          audience: https://agentbox.example.com
      grant_max_lifetime: 300s
      grant_skew: 30s
      credential_duration: 1h
      flush_timeout: 120s
      runtime_idle_timeout: 15m
      runtime_max_lifetime: 8h
`))
	if err != nil && strings.Contains(err.Error(), "workspace") {
		t.Fatalf("the documented keys: %v", err)
	}
}

// An interpreter is off unless a language is configured; configured, it
// needs the daemon that keeps it and a command to start it.
func TestCodeConfig(t *testing.T) {
	t.Parallel()

	withCode := func(change func(*config.Environment)) *config.Config {
		cfg := workspaceConfig(t, config.WorkspaceEnv{})
		env := &cfg.Environments[len(cfg.Environments)-1]
		env.Runtime.Code = config.CodeEnv{Python: &config.CodeLanguage{Command: []string{"python3"}}}

		if change != nil {
			change(env)
		}

		return cfg
	}

	cfg := workspaceConfig(t, config.WorkspaceEnv{})
	if err := cfg.Validate(); err != nil || cfg.Environments[len(cfg.Environments)-1].Runtime.Code.Enabled() {
		t.Fatalf("no interpreter configured: %v", err)
	}

	cfg = withCode(func(e *config.Environment) { e.Runtime.Code.Timeout = config.Duration(time.Hour) })
	if err := cfg.Validate(); err != nil || !cfg.Environments[len(cfg.Environments)-1].Runtime.Code.Enabled() {
		t.Fatalf("an interpreter: %v", err)
	}

	bad := map[string]func(*config.Environment){
		"the command mode":      func(e *config.Environment) { e.Runtime.Daemon = "command" },
		"no command":            func(e *config.Environment) { e.Runtime.Code.Python.Command = nil },
		"an empty command":      func(e *config.Environment) { e.Runtime.Code.Python.Command = []string{" "} },
		"a time limit over 1 h": func(e *config.Environment) { e.Runtime.Code.Timeout = config.Duration(2 * time.Hour) },
		"a negative time limit": func(e *config.Environment) { e.Runtime.Code.Timeout = config.Duration(-time.Second) },
	}

	for name, change := range bad {
		if withCode(change).Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// As a document: the keys are the documented ones, and no other.
	doc := `
server: {public_url: "https://agentbox.example.com"}
issuers: []
aws: {region: us-west-2, credential_mode: ambient}
environments:
  - name: tools
    backend: runtime
    runtime:
      arn: "arn:x"
      daemon: boxd
      daemon_port: 8000
      allowed_ports: [8000]
      code:
        python: {command: [python3]}
        timeout: 10m
`

	// The rest of the document is not a whole configuration; none of what
	// is said about it is about the interpreter.
	_, err := config.Parse([]byte(doc))
	if err != nil && (strings.Contains(err.Error(), "code") || strings.Contains(err.Error(), "not found")) {
		t.Fatalf("the documented keys: %v", err)
	}

	_, err = config.Parse([]byte(doc + "        javascript: {command: [node]}\n"))
	if err == nil || !strings.Contains(err.Error(), "javascript") {
		t.Errorf("a language that is not offered: %v", err)
	}
}
