package notifications

import (
	"context"
	_ "embed"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/spine"
	"github.com/alkem-io/server-go/internal/config"
)

//go:embed inbox_source.sql
var inboxSourceSQL string

//go:embed inbox_prepare.sql
var inboxPrepareSQL string

//go:embed inbox.sql
var inboxWriteSQL string

func Inbox(policy config.Inbox) func(context.Context, pgx.Tx, pgx.Tx, receipt.Report) error {
	return func(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
		return receipt.ImportJSONWithTargetArgs(ctx, source, target, report, inboxSourceSQL,
			inboxPrepareSQL+spine.ParkMissingUsersSQL+inboxWriteSQL, "import_inbox_report", []any{policy.Days, policy.Cap})
	}
}
