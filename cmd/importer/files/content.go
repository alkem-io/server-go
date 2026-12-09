package files

import (
	"context"
	_ "embed"
	"maps"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

//go:embed destination_copies.sql
var destinationUsesSQL string

//go:embed content_source.sql
var contentSourceSQL string

//go:embed content.sql
var contentSQL string

func RewriteContent(ctx context.Context, target pgx.Tx, report receipt.Report) error {
	var counts receipt.Report
	if _, err := target.Exec(ctx, contentSQL); err != nil {
		return err
	}
	if err := target.QueryRow(ctx, "FETCH ALL FROM import_uri_report").Scan(&counts); err != nil {
		return err
	}
	maps.Copy(report, counts)
	_, err := target.Exec(ctx, "CLOSE import_uri_report")
	return err
}
