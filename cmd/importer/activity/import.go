// Package activity imports the historical activity rows. It runs last:
// its subjects are posts, documents, rooms, spaces and actors written by every earlier family.
package activity

import (
	"context"
	_ "embed"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/cmd/importer/spine"
)

var (
	//go:embed source.sql
	sourceSQL string
	//go:embed write.sql
	writeSQL string
	//go:embed root.sql
	rootSQL string
	//go:embed insert.sql
	insertSQL string
)

// Import is the activity family.
func Import(ctx context.Context, read, target pgx.Tx, report actors.Report) error {
	return actors.ImportJSON(ctx, read, target, report, sourceSQL, writeSQL+spine.ParkMissingUsersSQL+rootSQL+insertSQL, "import_activity_report")
}
