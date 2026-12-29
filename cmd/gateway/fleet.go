package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/fleet"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
	"github.com/abhinandval/runpod-serverless-proxy/internal/runpod/manage"
)

const fleetUsage = `usage: gateway fleet <command> [-config config.yaml]

  plan    show how RunPod differs from the configuration; changes nothing`

// runFleet handles `gateway fleet ...`.
func runFleet(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(fleetUsage)
	}
	fs := flag.NewFlagSet("gateway fleet "+args[0], flag.ExitOnError)
	path := fs.String("config", "config.yaml", "path to the configuration file")
	switch args[0] {
	case "plan":
		fs.Parse(args[1:])
	default:
		return fmt.Errorf("unknown command %q\n%s", args[0], fleetUsage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	if cfg.Fleet.ManagementKey == "" {
		return errors.New("fleet.management_key is empty (is the environment variable it refers to set?)")
	}
	return fleetPlan(ctx, cfg, manage.New(cfg.Fleet.ManagementKey))
}

func fleetPlan(ctx context.Context, cfg *config.Config, mc *manage.Client) error {
	state := record.FleetState{}
	if cfg.Gateway.Database == "" {
		fmt.Println("note: gateway.database is not set, so no endpoint is known to be ours")
	} else {
		var err error
		if state, err = record.ReadFleet(cfg.Gateway.Database); err != nil {
			return err
		}
	}
	p, err := fleet.Build(ctx, cfg, state, mc)
	if err != nil {
		return err
	}
	p.Print(os.Stdout, false)
	if n := p.Count(fleet.Blocked); n > 0 {
		return fmt.Errorf("%d unit(s) blocked, see the lines marked with !", n)
	}
	return nil
}
