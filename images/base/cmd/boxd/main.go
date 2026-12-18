// Command boxd is the in-box daemon of agentbox's base image. See
// internal/boxd for what it serves.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxd"
)

func main() {
	contract := flag.String("contract-addr", env("BOXD_CONTRACT_ADDR", "0.0.0.0:8080"),
		"address of the Runtime container contract (/ping, /invocations)")
	box := flag.String("box-addr", env("BOXD_BOX_ADDR", "0.0.0.0:8000"),
		"address of the box protocol; its port must be in the runtime's allowedPorts")
	root := flag.String("root", env("BOXD_ROOT", "/workspace"), "workspace root")
	extra := flag.String("extra-file-roots", os.Getenv(boxd.ExtraRootsEnv),
		"directories outside the workspace, separated by colons, in which the file interfaces may read and "+
			"remove a regular file (default: none)")
	shell := flag.String("shell", os.Getenv("BOXD_SHELL"), "interactive shell (default $SHELL, /bin/bash, /bin/sh)")

	warmup := flag.String("warmup-command", os.Getenv("BOXD_WARMUP_COMMAND"),
		"shell command the build warmup hook (POST /warmup) runs once while the runtime is prepared")

	flag.Parse()

	// Started by boxd-init (process 1, root) boxd holds a socket to it, over
	// which the mount of a workspace is asked for.
	initc, err := boxd.InitFromEnv()
	if err != nil {
		log.Fatalf("boxd: %v", err)
	}

	if initc != nil {
		err = boxd.Harden()
		if err != nil {
			log.Fatalf("boxd: %v", err)
		}
	}

	d, err := boxd.New(boxd.Config{
		Root: *root, ExtraRoots: filepath.SplitList(*extra), Shell: *shell, Warmup: *warmup, Init: initc, Logf: log.Printf,
	})
	if err != nil {
		log.Fatalf("boxd: %v", err)
	}

	// As process 1 boxd inherits every orphan of the container. Under
	// boxd-init it asks for the orphans of its own descendants instead.
	if os.Getpid() != 1 {
		err = boxd.AdoptOrphans()
		if err != nil {
			log.Fatalf("boxd: %v", err)
		}
	}

	boxd.StartReaper()

	// Both listeners bind every interface because AgentCore reaches the
	// container over its network interface: the contract requires host
	// 0.0.0.0, and a session endpoint only reaches servers bound to it.
	servers := []*http.Server{
		{Addr: *contract, Handler: d.ContractHandler(), ReadHeaderTimeout: 10 * time.Second},
		{Addr: *box, Handler: d.BoxHandler(), ReadHeaderTimeout: 10 * time.Second},
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	failed := make(chan error, len(servers))

	for _, srv := range servers {
		go func() {
			log.Printf("boxd %s: listening on %s", boxd.Version, srv.Addr)

			serr := srv.ListenAndServe()
			if !errors.Is(serr, http.ErrServerClosed) {
				failed <- serr
			}
		}()
	}

	select {
	case <-ctx.Done():
	case err = <-failed:
		log.Printf("boxd: %v", err)
	}

	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, srv := range servers {
		_ = srv.Shutdown(shutdown)
	}

	_ = d.Close()

	if err != nil {
		os.Exit(1)
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}

	return fallback
}
