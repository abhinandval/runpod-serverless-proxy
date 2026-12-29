// Command gateway serves the client API: OpenAI- and Anthropic-style requests
// in, serverless units out. `gateway fleet` deploys those units. See
// docs/design.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/fleet"
	"github.com/abhinandval/runpod-serverless-proxy/internal/gateway"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "fleet" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := runFleet(ctx, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "gateway fleet:", err)
			os.Exit(1)
		}
		return
	}
	log.SetFlags(log.Ltime | log.LUTC)
	path := flag.String("config", "config.yaml", "path to the configuration file")
	flag.Parse()
	if flag.NArg() > 0 {
		log.Fatalf("gateway: unexpected argument %q (flags of `gateway fleet` go after the command)", flag.Arg(0))
	}

	cfg, err := config.Load(*path)
	if err != nil {
		log.Fatalf("gateway: %v", err)
	}
	if err := cfg.CheckServing(); err != nil {
		log.Fatalf("gateway: %v", err)
	}
	if path := cfg.Gateway.Database; path != "" {
		state, err := record.ReadFleet(path)
		if err != nil {
			log.Fatalf("gateway: %v", err)
		}
		fleet.Resolve(cfg, state)
	}
	g, err := gateway.New(cfg, nil)
	if err != nil {
		log.Fatalf("gateway: %v", err)
	}

	history := "no history (gateway.database is not set)"
	var store *record.Store
	if path := cfg.Gateway.Database; path != "" {
		if store, err = record.Open(path); err != nil {
			log.Fatalf("gateway: %v", err)
		}
		g.Records = store
		history = "history in " + path
	}

	// No write timeout: a response can be a stream that waits out a cold start.
	srv := &http.Server{Addr: cfg.Gateway.Listen, Handler: g, ReadHeaderTimeout: 30 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		stop() // a second signal ends the process at once
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			srv.Close() // cut off what is still running, so that it gets recorded
		}
	}()

	log.Printf("gateway: serving %d models from %d units on %s, %s", len(cfg.Models), len(cfg.Units), cfg.Gateway.Listen, history)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("gateway: %v", err)
	}
	// ListenAndServe returns as soon as shutdown begins; running requests and
	// their records still need a moment.
	<-stopped
	g.Wait()
	if store != nil {
		if err := store.Close(); err != nil {
			log.Printf("gateway: closing history: %v", err)
		}
	}
}
