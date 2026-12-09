// Package apikeys imports the users' MCP API keys (CFG03). Key hashes are secret-bearing: they move from source to
// target inside SQL and are never logged or reported.
package apikeys

import (
	"context"
	_ "embed"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

//go:embed source.sql
var sourceSQL string

//go:embed write.sql
var writeSQL string

func Import(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	var payload []byte
	if err := source.QueryRow(ctx, sourceSQL).Scan(&payload); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, writeSQL, pgx.QueryExecModeSimpleProtocol, string(payload)); err != nil {
		return err
	}
	var data struct{ Orphans []uuid.UUID }
	if err := json.Unmarshal(payload, &data); err != nil {
		return err
	}
	report.Refuse("CFG03", "source_orphan", data.Orphans...)
	count := report["CFG03"]
	count.Read += int64(len(data.Orphans))
	report["CFG03"] = count
	return report.ReadOutcomes(ctx, target, `SELECT 'CFG03',id,refusal IS NULL,refusal FROM import_api_keys`)
}
