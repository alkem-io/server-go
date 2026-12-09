package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/kratoscapture"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/identity"
)

var definition = kratoscapture.CaptureDefinition()
var installSQL, functionBody, verifySQL = definition.InstallSQL, definition.FunctionBody, definition.VerifySQL

var shapeJSON = []byte(identity.KratosCaptureShapeJSON())

var shape identity.CaptureShape

func init() {
	if err := json.Unmarshal(shapeJSON, &shape); err != nil {
		panic(err)
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) (result error) {
	if len(args) != 1 || (args[0] != "install" && args[0] != "verify") {
		return fmt.Errorf("usage: kratos-capture install|verify")
	}
	cfg, err := config.LoadKratosCapture()
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect Kratos database: %w", err)
	}
	defer func() { result = errors.Join(result, conn.Close(context.WithoutCancel(ctx))) }()
	status := "verified"
	setup := func(installing bool) error {
		return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if installing {
				var err error
				status, err = install(ctx, tx)
				if err != nil {
					return err
				}
			}
			if err := verify(ctx, tx); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO public.kratos_capture_state(key,value,updated_at) VALUES ('shape',$1,now()) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, shape.Version)
			return err
		})
	}
	installing := args[0] == "install"
	err = setup(installing)
	if installing && err != nil {
		if verifyErr := setup(false); verifyErr != nil {
			err = errors.Join(err, verifyErr)
		} else {
			status, err = "already installed", nil
		}
	}
	if err != nil {
		return fmt.Errorf("capture %s transaction: %w", args[0], err)
	}
	_, err = fmt.Fprintln(out, status)
	return err
}

func install(ctx context.Context, tx pgx.Tx) (string, error) {
	var fresh bool
	var mismatch string
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.kratos_outbox') IS NULL,(`+strings.TrimSuffix(strings.TrimSpace(verifySQL), ";")+`)`, functionBody, string(shapeJSON)).Scan(&fresh, &mismatch); err != nil {
		return "", fmt.Errorf("inspect capture shape: %w", err)
	}
	sql := installSQL + `; CREATE OR REPLACE FUNCTION public.capture_identity_change() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public AS ` + quoteLiteral(functionBody) + `;`
	for _, source := range shape.Sources {
		name := pgx.Identifier{source.Trigger}.Sanitize()
		table := pgx.Identifier{"public", source.Table}.Sanitize()
		sql += `DROP TRIGGER IF EXISTS ` + name + ` ON ` + table + `; CREATE TRIGGER ` + name + ` AFTER INSERT OR UPDATE OR DELETE ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION public.capture_identity_change();`
	}
	sql += `INSERT INTO public.kratos_capture_state(key,value,updated_at)
 SELECT 'installed_at',clock_timestamp()::text,clock_timestamp() WHERE ` + fmt.Sprint(mismatch != "") + `
 OR NOT EXISTS(SELECT FROM public.kratos_capture_state WHERE key='installed_at' AND value IS NOT NULL)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at;`
	result, err := tx.Exec(ctx, sql)
	if err != nil {
		return "", fmt.Errorf("install capture: %w", err)
	}
	status := "already installed"
	if fresh {
		status = "fresh install"
	} else if result.RowsAffected() > 0 {
		status = "repaired install"
	}
	return status, nil
}

func verify(ctx context.Context, tx pgx.Tx) error {
	var mismatch string
	if err := tx.QueryRow(ctx, verifySQL, functionBody, string(shapeJSON)).Scan(&mismatch); err != nil {
		return fmt.Errorf("verify capture: %w", err)
	}
	if mismatch != "" {
		return fmt.Errorf("kratos %s capture shape mismatch: %s", shape.Version, mismatch)
	}
	var installed bool
	if err := tx.QueryRow(ctx, `SELECT isfinite(value::timestamptz) FROM public.kratos_capture_state WHERE key='installed_at'`).Scan(&installed); err != nil {
		return fmt.Errorf("verify installation timestamp: %w", err)
	}
	if !installed {
		return fmt.Errorf("invalid capture installation timestamp")
	}
	return nil
}

func quoteLiteral(s string) string {
	return "E'" + strings.NewReplacer("\\", "\\\\", "'", "''").Replace(s) + "'"
}
