// Command server runs agentbox: a resource server that exposes Amazon Bedrock
// AgentCore capabilities (Code Interpreter, Runtime v2, Browser, Web Search,
// Gateway, Harness) to any agent over MCP, HTTP, A2A and WebSocket. The wiring
// is in internal/app.
//
// Two configuration files are read:
//
//   - the listeners and dependencies, from the file named by -c, else by
//     CONFIG_PATH, else configs/config.yaml (common-go);
//   - what agentbox trusts and offers (issuers, policy, environments, quotas,
//     the relay signer, the AWS roles), from the file named by
//     AGENTBOX_CONFIG, else configs/agentbox.yaml.
//
// Without a subcommand it runs the server. With one it runs an administration
// command against the same configuration and the same state store, and exits
// (internal/admin):
//
//	server [-c config.yaml] revoke-token   --issuer NAME --jti ID [--ttl 1h5m]
//	server [-c config.yaml] revoke-token   --token-id DIGEST [--ttl 24h]
//	server [-c config.yaml] revoke-subject --issuer NAME --partition VALUE... --subject SUB --ttl 720h
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ti/common-go/config"
	"github.com/ti/common-go/log"
	"github.com/ti/common-go/tracing"

	"github.com/aws300/agentbox/backend/internal/admin"
	"github.com/aws300/agentbox/backend/internal/app"
	abconfig "github.com/aws300/agentbox/backend/internal/config"
)

const (
	// defaultConfigURI is common-go's default for -c.
	defaultConfigURI = "configs/config.yaml"
	// adminTimeout bounds one administration command.
	adminTimeout = 30 * time.Second

	exitFailure = 1
	exitUsage   = 2
)

func main() {
	ctx := context.Background()

	if name, args, configURI, ok := subcommand(os.Args[1:]); ok {
		os.Exit(runAdmin(ctx, name, args, configURI, os.Stdout, os.Stderr))
	}

	cfg := app.DefaultConfig()

	// Loads the file and initializes the dependencies from their DSNs. A
	// configured Redis that does not answer fails here.
	err := config.Init(ctx, "", &cfg)
	if err != nil {
		log.Action("InitConfig").Fatal(err.Error())
	}

	// Unknown keys and invalid values are fatal: a typo must not silently
	// turn a restriction off.
	ab, err := abconfig.Load("")
	if err != nil {
		log.Action("InitAgentboxConfig").Fatal(err.Error())
	}

	// A no-op without OTEL_EXPORTER_OTLP_ENDPOINT.
	_, err = tracing.Init(ctx, tracing.WithServiceName("agentbox"))
	if err != nil {
		log.Action("InitTracing").Warn("tracing disabled: " + err.Error())
	}

	// Fails when an issuer's keys cannot be loaded, a policy does not parse or
	// the signing key cannot be read: agentbox never starts degraded.
	gs, err := app.New(ctx, &cfg, ab)
	if err != nil {
		log.Action("InitServer").Fatal(err.Error())
	}

	// Blocks until SIGINT/SIGTERM, then drains.
	err = gs.Run()
	if err != nil {
		log.Action("Server").Fatal(err.Error())
	}
}

// subcommand finds the first argument that is not a flag: the name of an
// administration subcommand, followed by its own arguments. Before it only
// the server's -c flag may appear; its value is returned. With no such
// argument, or with any other flag first, ok is false and the server starts
// and parses its flags exactly as it does without this function.
func subcommand(args []string) (name string, rest []string, configURI string, ok bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]

		switch {
		case arg == "-c" || arg == "--c":
			if i+1 < len(args) {
				configURI = args[i+1]
			}

			i++
		case strings.HasPrefix(arg, "-c="):
			configURI = strings.TrimPrefix(arg, "-c=")
		case strings.HasPrefix(arg, "--c="):
			configURI = strings.TrimPrefix(arg, "--c=")
		case strings.HasPrefix(arg, "-"):
			return "", nil, "", false
		default:
			return arg, args[i+1:], configURI, true
		}
	}

	return "", nil, "", false
}

// runAdmin runs one administration subcommand and returns the exit status.
// It loads the two configuration files the way the server does and opens the
// store the server would open, so that what it writes is what the running
// servers read. It starts no listener.
func runAdmin(ctx context.Context, name string, args []string, configURI string, out, errOut io.Writer) int {
	if !admin.Is(name) {
		_, _ = fmt.Fprintf(errOut, "server: unknown subcommand %q\n\n%s", name, admin.Usage)

		return exitUsage
	}

	cmd, err := admin.Parse(name, args, errOut)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		_, _ = fmt.Fprintf(errOut, "server: %v\n", err)

		return exitUsage
	}

	if configURI == "" {
		configURI = os.Getenv("CONFIG_PATH")
	}

	if configURI == "" {
		configURI = defaultConfigURI
	}

	cfg := app.DefaultConfig()

	// Connects to the configured Redis, as the server does.
	err = config.Init(ctx, configURI, &cfg)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "server: %s: %v\n", name, err)

		return exitFailure
	}

	ab, err := abconfig.Load("")
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "server: %s: %v\n", name, err)

		return exitFailure
	}

	store, shared := app.OpenStore(&cfg)

	ctx, cancel := context.WithTimeout(ctx, adminTimeout)
	defer cancel()

	err = cmd.Run(ctx, ab, store, shared, out)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "server: %v\n", err)

		return exitFailure
	}

	return 0
}
