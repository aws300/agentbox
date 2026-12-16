// Command server runs the viewer backend: auth.v1.AuthService (the sign-in of
// the view page) and viewer.v1.ViewerService (the page's API, which forwards
// to agentbox's internal listener). The wiring is in internal/app.
//
// The configuration is read from the file named by -c, else by CONFIG_PATH,
// else from configs/config.yaml.
package main

import (
	"context"

	"github.com/ti/common-go/config"
	"github.com/ti/common-go/log"
	"github.com/ti/common-go/tracing"

	"github.com/aws300/agentbox/viewer/backend/internal/app"
	"github.com/aws300/agentbox/viewer/backend/internal/server"
)

func main() {
	ctx := context.Background()

	// Loads the file and initializes the dependencies from their DSNs. A
	// configured DSN that cannot be used fails here: an auth issuer that
	// cannot be reached (auth never fails open), a Redis that does not
	// answer.
	cfg := app.DefaultConfig()

	err := config.Init(ctx, "", &cfg)
	if err != nil {
		log.Action("InitConfig").Fatal(err.Error())
	}

	// Exports the spans common-go creates when apis.tracing is on, configured
	// by the standard OTEL_* environment. A no-op without
	// OTEL_EXPORTER_OTLP_ENDPOINT. Spans carry the method and the status of
	// a call, never a message.
	_, err = tracing.Init(ctx, tracing.WithServiceName("agentbox-viewer"))
	if err != nil {
		log.Action("InitTracing").Warn("tracing disabled: " + err.Error())
	}

	// The session cookies: always on, encrypted with COOKIE_KEY.
	cookies, err := server.NewCookieManagerFromEnv()
	if err != nil {
		log.Action("InitCookies").Fatal(err.Error())
	}

	// Reads the client certificate of the agentbox connection.
	gs, err := app.New(ctx, &cfg, cookies)
	if err != nil {
		log.Action("InitServer").Fatal(err.Error())
	}

	// Blocks until SIGINT/SIGTERM, then drains. A server that could not start
	// (a port in use) is an error, so that the process exits non-zero.
	err = gs.Run()
	if err != nil {
		log.Action("Server").Fatal(err.Error())
	}
}
