package rooms

import (
	"context"
	_ "embed"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

//go:embed source.sql
var sourceSQL string

//go:embed write.sql
var writeSQL string

//go:embed names.sql
var SyncNamesSQL string

func Import(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	return receipt.ImportJSON(ctx, source, target, report, sourceSQL, writeSQL, "import_rooms_report")
}
