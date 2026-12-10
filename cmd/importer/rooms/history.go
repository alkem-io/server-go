package rooms

import (
	"context"
	_ "embed"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/spine"
)

//go:embed history_source.sql
var historySourceSQL string

//go:embed history_media.sql
var historyMediaSQL string

//go:embed history_write.sql
var historyWriteSQL string

//go:embed history_prepare.sql
var historyPrepareSQL string

//go:embed history_admit.sql
var historyAdmitSQL string

//go:embed history_reads.sql
var historyReadsSQL string

// StageHistory resolves source file IDs before the byte inventory is read.
func StageHistory(ctx context.Context, source, synapse, target pgx.Tx) error {
	var rooms, staged, stagingKeys, payload, media []byte
	if err := target.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(jsonb_build_object('source_id',source_id,'target_id',target_id) ORDER BY source_id),'[]')
 FROM (
  SELECT source_id,target_id FROM import_entity_ids WHERE source_table='room'
  UNION SELECT r.id,NULL FROM import_rooms r WHERE r.refusal='room_member_cardinality'
    AND NOT EXISTS(SELECT FROM import_entity_ids e WHERE e.source_table='room' AND e.source_id=r.id)
 ) rooms`).Scan(&rooms); err != nil {
		return err
	}
	if err := source.QueryRow(ctx, `SELECT
 COALESCE(jsonb_agg(jsonb_build_object('source_id',id,'media_key',"externalReference")),'[]'),
 COALESCE(jsonb_agg(DISTINCT "externalReference"),'[]') FROM admitted.file
 WHERE "storageBucketId"='00000000-0000-4000-8000-000000000013' AND NULLIF("externalReference",'') IS NOT NULL`).Scan(&staged, &stagingKeys); err != nil {
		return err
	}
	if err := synapse.QueryRow(ctx, historySourceSQL, string(rooms), string(stagingKeys)).Scan(&payload); err != nil {
		return err
	}
	if err := source.QueryRow(ctx, `WITH wanted AS (
 SELECT DISTINCT media_key FROM jsonb_to_recordset($1::jsonb->'events') e(media_key text)
 WHERE media_key IS NOT NULL)
 SELECT COALESCE(jsonb_agg(jsonb_build_object('source_id',f.id,'media_key',w.media_key)),'[]')
 FROM wanted w JOIN public.file f ON f."externalReference"=w.media_key
 WHERE EXISTS(SELECT FROM admitted.file a WHERE a.id=f.id)
 OR NOT EXISTS(SELECT FROM admitted.storage_bucket b WHERE b.id=f."storageBucketId")`, string(payload)).Scan(&media); err != nil {
		return err
	}
	_, err := target.Exec(ctx, `CREATE TEMP TABLE import_history_capture ON COMMIT DROP AS SELECT $1::jsonb payload;
 `+historyMediaSQL+historyPrepareSQL,
		pgx.QueryExecModeSimpleProtocol, string(payload), string(media), string(staged))
	return err
}

// AdmitHistory fixes the surviving relation graph before Matrix media can claim an owner.
func AdmitHistory(ctx context.Context, target pgx.Tx, available []uuid.UUID) error {
	if _, err := target.Exec(ctx, `
 UPDATE import_history SET rejected='unmapped_media'
 WHERE rejected IS NULL AND locator_id IS NOT NULL AND NOT file_id=ANY(COALESCE($1::uuid[],'{}'))`, available); err != nil {
		return err
	}
	_, err := target.Exec(ctx, historyAdmitSQL+spine.ParkMissingUsersSQL)
	return err
}

func History(ctx context.Context, target pgx.Tx, report receipt.Report) error {
	if err := receipt.ImportJSON(ctx, target, target, report, "SELECT payload FROM import_history_capture",
		historyWriteSQL+historyReadsSQL, "import_history_report"); err != nil {
		return err
	}
	const staging = "FIL04/staging"
	delete(report, staging)
	if err := report.ReadOutcomes(ctx, target, `SELECT 'FIL04/staging',s.source_id,f.id IS NOT NULL,
 CASE WHEN f.id IS NOT NULL THEN NULL WHEN m.file_id IS NULL THEN 'source_bytes_unavailable'
      WHEN r.media_key IS NOT NULL THEN 'unavailable_media_message' ELSE 'orphaned_upload' END
 FROM import_history_staged_origins s LEFT JOIN import_file_media m ON m.file_id=s.source_id
 LEFT JOIN file f ON f.id=s.source_id
 LEFT JOIN import_history_staging_refs r ON r.media_key=s.media_key`); err != nil {
		return err
	}
	for _, area := range []string{"EXT02", "FIL02"} {
		for reason, refused := range report[staging].Refusals {
			if reason != "source_bytes_unavailable" {
				report.Refuse(area, reason, refused.IDs...)
			}
		}
	}
	_, err := target.Exec(ctx, "CLOSE import_history_report")
	return err
}

//go:embed agents_source.sql
var agentSourceSQL string

//go:embed agents_write.sql
var agentWriteSQL string

func BindAgents(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	return receipt.ImportJSON(ctx, source, target, report, agentSourceSQL, agentWriteSQL, "import_room_agents_report")
}
