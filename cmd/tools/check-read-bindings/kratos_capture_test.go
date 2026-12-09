package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCaptureProviderBoundaryDoesNotAuthorizeCoreOrNewCapabilities(t *testing.T) {
	root := cliCheckerModule(t, "")
	const provider = `package kratoscapture
import "github.com/jackc/pgx/v5"
import "github.com/jackc/pgx/v5/pgxpool"
type Source struct{pool *pgxpool.Pool;listener *pgx.Conn}
func(s *Source)Next(){s.pool.Query()}
`
	writeBoundaryFile(t, root, "internal/adapter/kratoscapture/source.go", provider)
	status, _, stderr := checkerRun(t, root)
	require.Zero(t, status, stderr)
	for _, trial := range []struct{ name, path, source, diagnostic string }{
		{"unreviewed method", "internal/adapter/kratoscapture/source.go", provider + `func(s *Source)Escape()*pgxpool.Pool{return s.pool}`, "Source.Escape: raw database capability outside scope"},
		{"transaction capability", "internal/adapter/kratoscapture/source.go", provider + `func(s *Source)Ack(tx pgx.Tx){_=tx.Conn()}`, "Source.Ack: raw database capability outside scope: github.com/jackc/pgx/v5.Tx"},
		{"core pool", "internal/adapter/postgres/escape.go", `package postgres;import "github.com/jackc/pgx/v5/pgxpool";func Capture(pool *pgxpool.Pool){pool.Query()}`, "escape.go:Capture: raw database capability outside scope"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			writeBoundaryFile(t, root, trial.path, trial.source)
			status, stdout, stderr := checkerRun(t, root)
			require.Equal(t, 1, status, stderr)
			require.Empty(t, stdout)
			require.Contains(t, stderr, trial.diagnostic)
			require.NotContains(t, stderr, "undefined:")
			writeBoundaryFile(t, root, "internal/adapter/kratoscapture/source.go", provider)
		})
	}
}
