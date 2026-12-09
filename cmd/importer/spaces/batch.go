package spaces

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/spine"
)

// Stage copies a family's source projection to the target transaction.
func Stage(ctx context.Context, source, target pgx.Tx, sourceSQL, stageSQL string, args ...any) error {
	var payload string
	if err := source.QueryRow(ctx, sourceSQL, args...).Scan(&payload); err != nil {
		return err
	}
	_, err := target.Exec(ctx, stageSQL, pgx.QueryExecModeSimpleProtocol, payload)
	return err
}

// Mint replaces each admitted source handle with the shared namespace allocator's result.
// The first two columns of query are the target and source IDs and may differ.
func Mint(ctx context.Context, tx pgx.Tx, report receipt.Report, table, query string) error {
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return err
	}
	var intents []spine.PreparedHandleIntent
	for rows.Next() {
		var intent spine.PreparedHandleIntent
		if err := rows.Scan(&intent.EntityID, &intent.Source.Key, &intent.Scope, &intent.EntityType,
			&intent.Source.Table, &intent.MintInput); err != nil {
			rows.Close()
			return err
		}
		intent.Kind = spine.LegacyFamily(intent.Source.Table)
		intents = append(intents, intent)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	proposal, err := spine.PrepareHandles(ctx, tx, intents)
	if err != nil {
		return err
	}
	sourceIDs := make([]uuid.UUID, 0, len(proposal.Handles))
	handles := make([]string, 0, len(proposal.Handles))
	changed := report["handle/served_url"]
	for _, assignment := range proposal.Handles {
		sourceIDs = append(sourceIDs, *assignment.Intent.Source.Key)
		handles = append(handles, assignment.Handle)
		if assignment.Intent.Source.Table != "template_content_space" && *assignment.Intent.MintInput != assignment.Handle {
			changed.AlteredIDs = append(changed.AlteredIDs, *assignment.Intent.Source.Key)
		}
	}
	report["handle/served_url"] = changed
	_, err = tx.Exec(ctx, "UPDATE "+pgx.Identifier{table}.Sanitize()+` s SET handle=h.handle
 FROM unnest($1::uuid[],$2::text[]) h(id,handle) WHERE h.id=s.id`, sourceIDs, handles)
	return err
}
