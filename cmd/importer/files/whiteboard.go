package files

import (
	"bytes"
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func readDocumentAssets(ctx context.Context, source, target pgx.Tx) error {
	if _, err := target.Exec(ctx, `
 CREATE TEMP TABLE import_document_rewrites(source_table text,source_id uuid,document_id uuid UNIQUE,snapshot bytea,
  assets jsonb NOT NULL,counts jsonb NOT NULL,refusal text,applied boolean NOT NULL DEFAULT false,
  PRIMARY KEY(source_table,source_id)) ON COMMIT DROP`); err != nil {
		return err
	}
	var prepared bool
	if err := source.QueryRow(ctx, "SELECT to_regclass('import_preparation.document_rewrite') IS NOT NULL").Scan(&prepared); err != nil {
		return err
	}
	if prepared {
		staged, err := source.Query(ctx, `SELECT source_table,source_id,snapshot,assets,counts,refusal FROM import_preparation.document_rewrite`)
		if err != nil {
			return err
		}
		_, err = target.CopyFrom(ctx, pgx.Identifier{"import_document_rewrites"},
			[]string{"source_table", "source_id", "snapshot", "assets", "counts", "refusal"}, staged)
		staged.Close()
		if err != nil {
			return err
		}
	}
	_, err := target.Exec(ctx, `
 INSERT INTO import_document_rewrites(source_table,source_id,document_id,assets,counts,refusal)
 SELECT m.source_table,m.source_id,d.id,'[]','{}',
  CASE WHEN m.source_table='whiteboard' THEN 'missing_whiteboard_preparation' ELSE 'missing_document_preparation' END
 FROM import_entity_ids m JOIN document d ON d.id=m.target_id
 WHERE m.source_table IN ('whiteboard','memo','callout_contribution_defaults')
 ON CONFLICT(source_table,source_id) DO UPDATE SET document_id=excluded.document_id;
 INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT a.source_id,w.document_id,entity_bucket(w.document_id),e.updated_at,
  CASE WHEN w.source_table='memo' THEN 'memo_image' ELSE 'whiteboard_image' END
 FROM import_document_rewrites w JOIN entity e ON e.id=w.document_id
 CROSS JOIN LATERAL jsonb_to_recordset(w.assets) a(source_id uuid)
 WHERE w.refusal IS NULL`)
	return err
}

func publishDocumentRewrites(ctx context.Context, target pgx.Tx, store *importStorage, rows []file, refs []reference, placed map[[2]uuid.UUID]int) error {
	positions := make(map[uuid.UUID]int, len(rows))
	for i, f := range rows {
		positions[f.ID] = i
	}
	bodies := map[uuid.UUID]uuid.UUID{}
	for _, r := range refs {
		if r.Slot == "version" {
			bodies[r.Owner] = *r.File
		}
	}
	rewrites, err := target.Query(ctx, `
 SELECT w.document_id,w.snapshot,
  ARRAY(SELECT (a->>'source_id')::uuid FROM jsonb_array_elements(w.assets) a),
  ARRAY(SELECT (a->>'file_id')::uuid FROM jsonb_array_elements(w.assets) a),
  ARRAY(SELECT COALESCE(a->>'staging_id',a->>'file_id')::uuid FROM jsonb_array_elements(w.assets) a)
 FROM import_document_rewrites w JOIN document d ON d.id=w.document_id
 WHERE w.refusal IS NULL AND w.snapshot IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rewrites.Close()
	var applied []uuid.UUID
	for rewrites.Next() {
		var owner uuid.UUID
		var snapshot []byte
		var sources, originals, locators []uuid.UUID
		if err := rewrites.Scan(&owner, &snapshot, &sources, &originals, &locators); err != nil {
			return err
		}
		body, ok := positions[bodies[owner]]
		if !ok {
			continue
		}
		resolved := len(sources) == 0
		for i, source := range sources {
			destination := originals[i]
			if index, present := placed[[2]uuid.UUID{source, owner}]; present {
				destination = rows[index].ID
				resolved = true
			}
			if destination != locators[i] {
				snapshot = bytes.ReplaceAll(snapshot, []byte(locators[i].String()), []byte(destination.String()))
			}
		}
		if !resolved {
			continue
		}
		size := int64(len(snapshot))
		hash, err := store.publishBytes(ctx, snapshot)
		if err != nil {
			return err
		}
		rows[body].Hash, rows[body].Size = hash, size
		applied = append(applied, owner)
	}
	if err := rewrites.Err(); err != nil {
		return err
	}
	_, err = target.Exec(ctx, `
 UPDATE import_document_rewrites w SET applied=w.document_id=ANY(COALESCE($1::uuid[],'{}')),
  refusal=CASE WHEN w.document_id=ANY(COALESCE($1::uuid[],'{}')) THEN NULL ELSE 'unavailable_rewritten_snapshot_operand' END
 WHERE w.refusal IS NULL AND w.snapshot IS NOT NULL AND EXISTS(SELECT FROM document d WHERE d.id=w.document_id)`, applied)
	return err
}
