package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func runIdentityCommand(ctx context.Context, args []string, output io.Writer) error {
	const usage = "usage: core identity reconcile-unconfirmed [--confirm]"
	if len(args) == 0 || args[0] != "reconcile-unconfirmed" {
		return logging.Diagnostic(usage)
	}
	flags := flag.NewFlagSet("reconcile-unconfirmed", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	confirmed := flags.Bool("confirm", false, "apply the reconciliation")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return logging.Diagnostic(usage)
	}

	cfg, err := config.LoadCore()
	if err != nil {
		return err
	}
	// This command visits bindings serially and has no HTTP traffic to prepare for.
	cfg.DB.PoolMin = 1
	pool, err := openDatabase(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer pool.Close()
	store := postgres.NewStore(pgscope.New(pool), cfg.Policy)
	bindings, err := store.IdentityCaptureBindings(ctx)
	if err != nil {
		return err
	}
	bindings = slices.DeleteFunc(bindings, func(binding app.IdentityCaptureBinding) bool { return binding.State != "unconfirmed" })
	for _, binding := range bindings {
		if _, err := fmt.Fprintf(output, "actor %s kratos %s\n", binding.ActorID, binding.IdentityID); err != nil {
			return err
		}
	}
	if !*confirmed {
		_, err := fmt.Fprintln(output, "Preview only. Run with --confirm to reconcile the listed bindings.")
		return err
	}

	service := app.IdentityCaptureService{Repository: store, Identities: kratos.NewClient(cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL, cfg.Policy.Identity.OIDCProviders...)}
	for _, binding := range bindings {
		if err := service.ReconcileUnconfirmed(ctx, binding); err != nil {
			return fmt.Errorf("reconcile actor %s: %w", binding.ActorID, err)
		}
	}
	return nil
}
