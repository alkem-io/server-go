package rooms

import (
	"context"
	_ "embed"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/spine"
)

//go:embed source.sql
var sourceSQL string

//go:embed write.sql
var writeSQL string

//go:embed names.sql
var SyncNamesSQL string

func Import(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	if err := receipt.ImportJSON(ctx, source, target, report, sourceSQL, writeSQL, "import_rooms_report"); err != nil {
		return err
	}
	rows, err := target.Query(ctx, `SELECT id,display_name FROM import_rooms
 WHERE refusal IS NULL AND kind='group' AND display_name IS NOT NULL`)
	if err != nil {
		return err
	}
	titles := map[uuid.UUID]string{}
	var id uuid.UUID
	var title string
	if _, err = pgx.ForEachRow(rows, []any{&id, &title}, func() error {
		titles[id] = title
		return nil
	}); err != nil {
		return err
	}
	shortened := spine.ShortenTitles(titles)
	report["MSG02/shortened_group_titles"] = receipt.Count{Written: int64(len(shortened)), AlteredIDs: shortened}
	payload, err := json.Marshal(titles)
	if err != nil {
		return err
	}
	_, err = target.Exec(ctx, `INSERT INTO profile(entity_id,display_name,updated_at)
 SELECT r.id,t.title,r.updated_at FROM jsonb_each_text($1::jsonb) t(id,title) JOIN import_rooms r ON r.id=t.id::uuid`, string(payload))
	return err
}
