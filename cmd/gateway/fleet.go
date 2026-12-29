package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/abhinandval/runpod-serverless-proxy/internal/config"
	"github.com/abhinandval/runpod-serverless-proxy/internal/fleet"
	"github.com/abhinandval/runpod-serverless-proxy/internal/record"
	"github.com/abhinandval/runpod-serverless-proxy/internal/runpod/manage"
)

const fleetUsage = `usage: gateway fleet <command> [-config config.yaml]

  plan    show how RunPod differs from the configuration; changes nothing
  apply   show the plan, ask, then make the changes
          -prune  also delete endpoints whose unit was removed
          -yes    do not ask
          -wait   then wait until no worker has old settings, up to 15 minutes`

// How often and how long -wait looks for workers with old settings.
const (
	waitEvery = 5 * time.Second
	waitLimit = 15 * time.Minute
)

// runFleet handles `gateway fleet ...`.
func runFleet(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(fleetUsage)
	}
	fs := flag.NewFlagSet("gateway fleet "+args[0], flag.ExitOnError)
	path := fs.String("config", "config.yaml", "path to the configuration file")
	var prune, yes, wait bool
	switch args[0] {
	case "plan":
	case "apply":
		fs.BoolVar(&prune, "prune", false, "also delete endpoints whose unit was removed from the configuration")
		fs.BoolVar(&yes, "yes", false, "apply without asking")
		fs.BoolVar(&wait, "wait", false, "wait until no worker has old settings, up to 15 minutes")
	default:
		return fmt.Errorf("unknown command %q\n%s", args[0], fleetUsage)
	}
	fs.Parse(args[1:])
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
	mc := manage.New(cfg.Fleet.ManagementKey)
	if args[0] == "apply" {
		return fleetApply(ctx, cfg, mc, prune, yes, wait)
	}
	return fleetPlan(ctx, cfg, mc)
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
	printBalance(ctx, mc)
	return blocked(p)
}

func fleetApply(ctx context.Context, cfg *config.Config, mc *manage.Client, prune, yes, wait bool) error {
	if cfg.Gateway.Database == "" {
		return errors.New("gateway.database is not set: apply needs it to remember which endpoints are ours")
	}
	store, err := record.OpenFleet(cfg.Gateway.Database)
	if err != nil {
		return err
	}
	defer store.Close()
	state, err := store.State()
	if err != nil {
		return err
	}
	p, err := fleet.Build(ctx, cfg, state, mc)
	if err != nil {
		return err
	}
	p.Print(os.Stdout, prune)
	printBalance(ctx, mc)
	if p.Pending(prune) && !yes {
		fmt.Print("\nMake these changes? [y/N] ")
		if !confirmed(ctx, os.Stdin) {
			return errors.New("nothing was changed")
		}
	}
	a := &fleet.Applier{Client: mc, Store: store, Prune: prune, Logf: func(format string, args ...any) { fmt.Printf(format+"\n", args...) }}
	if err := a.Apply(ctx, p, cfg.Fleet.HFToken); err != nil {
		return err
	}
	if p.Count(fleet.Create) > 0 {
		fmt.Println("restart the gateway if it is running, so that it finds the new endpoints")
	}
	if wait {
		if err := a.Wait(ctx, p, waitEvery, waitLimit); err != nil {
			return err
		}
	}
	return blocked(p)
}

// printBalance shows what is left on the account. A key without access to
// billing is no reason to stop.
func printBalance(ctx context.Context, mc *manage.Client) {
	b, err := mc.Balance(ctx)
	if err != nil {
		fmt.Printf("account balance: unknown (%v)\n", err)
		return
	}
	fmt.Printf("account balance: $%.2f (%s)\n", b.Amount, strings.ToLower(b.Mode))
}

func blocked(p *fleet.Plan) error {
	if n := p.Count(fleet.Blocked); n > 0 {
		return fmt.Errorf("%d unit(s) blocked, see the lines marked with !", n)
	}
	return nil
}

// confirmed reads one line and reports whether it says yes.
func confirmed(ctx context.Context, in io.Reader) bool {
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(in).ReadString('\n')
		answer <- strings.ToLower(strings.TrimSpace(line))
	}()
	select {
	case a := <-answer:
		return a == "y" || a == "yes"
	case <-ctx.Done():
		return false
	}
}
