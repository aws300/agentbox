package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Backends of an environment.
const (
	// BackendCodeInterpreter is AgentCore Code Interpreter: Python, JS/TS and
	// shell on a fixed AWS image.
	BackendCodeInterpreter = "code_interpreter"
	// BackendRuntime is AgentCore Runtime v2: a custom container. Never
	// Runtime Instances.
	BackendRuntime = "runtime"
	// BackendBrowser is AgentCore Browser.
	BackendBrowser = "browser"
)

// Environment is an admin-defined, named configuration: the backend, the
// AgentCore resource, the network (a property of that resource) and the
// limits. A request selects one by name and can set none of this
// (docs/architecture.zh.md §3, §6.1).
type Environment struct {
	// Name is what requests and policies refer to: Environment::"<name>".
	Name string `yaml:"name"`
	// Backend is code_interpreter, runtime or browser.
	Backend string `yaml:"backend"`
	// Version is recorded in a box at its first creation; retries reuse it.
	// Change it when the AgentCore resource behind the name changes.
	Version string `yaml:"version"`
	// Description is shown to tools/list.
	Description string `yaml:"description"`

	CodeInterpreter CodeInterpreterEnv `yaml:"code_interpreter"`
	Runtime         RuntimeEnv         `yaml:"runtime"`
	Browser         BrowserEnv         `yaml:"browser"`

	// MaxSessionTTL is the absolute lifetime of a session. Default and
	// maximum 8h.
	MaxSessionTTL Duration `yaml:"max_session_ttl"`
	// DefaultIdleTimeout applies when a request names none; MaxIdleTimeout
	// caps what a request may ask for. Defaults 15m and MaxSessionTTL.
	DefaultIdleTimeout Duration `yaml:"default_idle_timeout"`
	MaxIdleTimeout     Duration `yaml:"max_idle_timeout"`

	// Workspace lets a box of the environment mount one access point of a
	// file system at /workspace when its creation carries a signed grant
	// (workspace.go). Off by default.
	Workspace WorkspaceEnv `yaml:"workspace"`
}

// CodeInterpreterEnv selects the Code Interpreter resource.
type CodeInterpreterEnv struct {
	// Identifier of the interpreter. Default "aws.codeinterpreter.v1", the
	// AWS-managed one without network access.
	Identifier string `yaml:"identifier"`
}

// RuntimeEnv selects the Runtime v2 resource and how the box is reached.
type RuntimeEnv struct {
	// ARN of the agent runtime; Qualifier is its endpoint name.
	ARN       string `yaml:"arn"`
	Qualifier string `yaml:"qualifier"`
	// Auth is the runtime's inbound authentication: "iam" (default) or
	// "jwt" (the runtime trusts the relay issuer).
	Auth string `yaml:"auth"`
	// Daemon is how commands and files reach the box: "command" (default)
	// uses InvokeAgentRuntimeCommand and needs nothing in the image; "boxd"
	// talks to the daemon of images/base over the session endpoint and adds
	// binary files and the interactive shell.
	Daemon string `yaml:"daemon"`
	// DaemonPort is the port boxd listens on. It must be in allowed_ports.
	DaemonPort int `yaml:"daemon_port"`
	// AllowedPorts are the ports declared on the runtime (allowedPorts).
	// Ports are those of them a caller may reach through the sandbox domain.
	AllowedPorts []int `yaml:"allowed_ports"`
	Ports        []int `yaml:"ports"`
	// PassIdentity true hands the box a relay token whose audience is this
	// runtime, in a custom request header. Off by default: a box holds no
	// token.
	PassIdentity bool `yaml:"pass_identity"`
	// Workdir is the working directory of commands. Default "/workspace".
	Workdir string `yaml:"workdir"`
	// Desktop true says the image carries a graphical desktop driven with
	// the sanddesk command (images/desktop). Boxes of the environment then
	// get the desktop_* tools. Off by default.
	Desktop bool `yaml:"desktop"`
	// Code makes the boxes of the environment run code (ExecuteCode) in a
	// session that keeps its state between calls, like the interpreter of
	// a Code Interpreter environment. It needs daemon: boxd with boxd 0.8.0
	// or later, and the interpreter in the image. Off unless a language is
	// configured.
	Code CodeEnv `yaml:"code"`
}

// CodeEnv configures ExecuteCode of a runtime environment.
type CodeEnv struct {
	// Python, when set, is the Python interpreter of the image.
	Python *CodeLanguage `yaml:"python"`
	// Timeout bounds one execution: it is interrupted after it. Default
	// 300s, at most 3600s, like a command.
	Timeout Duration `yaml:"timeout"`
}

// CodeLanguage is how one language is run.
type CodeLanguage struct {
	// Command is the interpreter and its arguments, e.g. ["python3"]. It
	// runs as the user of the box, in the working directory of commands.
	Command []string `yaml:"command"`
}

// Enabled reports whether the environment runs code.
func (c *CodeEnv) Enabled() bool { return c.Python != nil }

// maxCodeTimeout is the longest one execution may take.
const maxCodeTimeout = time.Hour

// BrowserEnv selects the Browser resource.
type BrowserEnv struct {
	// Identifier of the browser. Default "aws.browser.v1".
	Identifier string `yaml:"identifier"`
	// ViewportWidth and ViewportHeight in pixels. Default 1456 x 819.
	ViewportWidth  int `yaml:"viewport_width"`
	ViewportHeight int `yaml:"viewport_height"`
	// AllowDirectCDP true lets a principal that policy permits
	// browser:direct obtain the AWS CDP address. Off by default.
	AllowDirectCDP bool `yaml:"allow_direct_cdp"`
	// MaxConnection is the longest one CDP proxy connection may last.
	// Default: the session lifetime.
	MaxConnection Duration `yaml:"max_connection"`
	// LiveViewTTL is the lifetime of a presigned Live View address.
	// Default 60s, maximum 300s.
	LiveViewTTL Duration `yaml:"live_view_ttl"`
}

// IsBox reports whether the environment hosts boxes.
func (e *Environment) IsBox() bool {
	return e.Backend == BackendCodeInterpreter || e.Backend == BackendRuntime
}

func validateEnvironments(envs []Environment) error {
	var errs []error

	seen := map[string]bool{}

	for i := range envs {
		e := &envs[i]
		at := fmt.Sprintf("environments[%d]", i)

		if e.Name == "" || seen[e.Name] {
			errs = append(errs, fmt.Errorf("%s.name %q must be set and unique", at, e.Name))
		}

		seen[e.Name] = true

		switch e.Backend {
		case BackendCodeInterpreter, BackendBrowser:
		case BackendRuntime:
			errs = append(errs, e.Runtime.validate(at+".runtime"))
		default:
			errs = append(errs, fmt.Errorf("%s.backend %q: code_interpreter, runtime or browser", at, e.Backend))
		}

		if e.MaxSessionTTL.D() > maxSessionTTL {
			errs = append(errs, fmt.Errorf("%s.max_session_ttl: at most 8h", at))
		}

		errs = append(errs, e.Workspace.validate(at+".workspace", e))

		if e.Browser.LiveViewTTL.D() > maxLiveViewTTL {
			errs = append(errs, fmt.Errorf("%s.browser.live_view_ttl: at most 300s", at))
		}
	}

	return errors.Join(errs...)
}

func (r *RuntimeEnv) validate(at string) error {
	var errs []error

	if r.ARN == "" {
		errs = append(errs, fmt.Errorf("%s.arn is required", at))
	}

	if r.Auth != "" && r.Auth != "iam" && r.Auth != "jwt" {
		errs = append(errs, fmt.Errorf("%s.auth: iam or jwt", at))
	}

	if r.Daemon != "" && r.Daemon != "command" && r.Daemon != "boxd" {
		errs = append(errs, fmt.Errorf("%s.daemon: command or boxd", at))
	}

	allowed := map[int]bool{}
	for _, p := range r.AllowedPorts {
		allowed[p] = true
	}

	if r.Daemon == "boxd" && !allowed[r.DaemonPort] {
		errs = append(errs, fmt.Errorf("%s.daemon_port must be one of allowed_ports", at))
	}

	if r.Desktop && r.Daemon != "boxd" {
		errs = append(errs, fmt.Errorf("%s.desktop needs daemon: boxd", at))
	}

	if r.Code.Enabled() && r.Daemon != "boxd" {
		errs = append(errs, fmt.Errorf("%s.code needs daemon: boxd", at))
	}

	if p := r.Code.Python; p != nil && (len(p.Command) == 0 || strings.TrimSpace(p.Command[0]) == "") {
		errs = append(errs, fmt.Errorf("%s.code.python.command is required, e.g. [python3]", at))
	}

	if t := r.Code.Timeout.D(); t < 0 || t > maxCodeTimeout {
		errs = append(errs, fmt.Errorf("%s.code.timeout: at most %s", at, maxCodeTimeout))
	}

	for _, p := range r.Ports {
		if !allowed[p] || (r.Daemon == "boxd" && p == r.DaemonPort) {
			errs = append(errs, fmt.Errorf("%s.ports: %d must be in allowed_ports and not the daemon port", at, p))
		}
	}

	return errors.Join(errs...)
}
