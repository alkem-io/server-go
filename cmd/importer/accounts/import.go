package accounts

import (
	"context"
	_ "embed"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

//go:embed source.sql
var sourceSQL string

//go:embed accounts_write.sql
var writeSQL string

func Import(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
	return actors.ImportJSON(ctx, source, target, report, sourceSQL, writeSQL, "import_accounts_report")
}
