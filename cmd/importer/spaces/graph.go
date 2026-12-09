package spaces

import (
	"context"
	_ "embed"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

//go:embed graph_source.sql
var graphSource string

//go:embed graph_stage.sql
var graphStage string

//go:embed graph_write.sql
var graphWrite string

//go:embed trusted_orgs.sql
var trustedOrganizations string

//go:embed guidelines_source.sql
var guidelinesSource string

//go:embed guidelines_write.sql
var guidelinesWrite string

func Import(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	if err := importGraph(ctx, source, target, report, false); err != nil {
		return err
	}
	if err := report.ReadOutcomes(ctx, target, homeSpaces); err != nil {
		return err
	}
	removed, err := target.Exec(ctx, `DELETE FROM entity_attribute a USING attribute_type t
 WHERE a.attribute_type_id=t.id AND (t.namespace,t.name)=('core','user_settings') AND a.value='{}'::jsonb`)
	if err != nil {
		return err
	}
	count := report["user_settings"]
	count.Written -= removed.RowsAffected()
	count.Skipped += removed.RowsAffected()
	report["user_settings"] = count
	return nil
}

// A user's home space names a legacy space id and spaces take new ids, so the actors family's
// value is remapped here; without an imported space the home space is dropped and counted (auto_redirect needs an id).
const homeSpaces = `WITH home AS (
 SELECT a.entity_id,a.attribute_type_id,m.target_id FROM entity_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id AND (t.namespace,t.name)=('core','user_settings')
 LEFT JOIN import_entity_ids m ON m.source_table='space' AND m.source_id::text=a.value#>>'{home_space,id}'
 WHERE a.value#>>'{home_space,id}' IS NOT NULL
), remapped AS (
 UPDATE entity_attribute a SET value=CASE WHEN h.target_id IS NULL THEN a.value-'home_space'
  ELSE jsonb_set(a.value,'{home_space,id}',to_jsonb(h.target_id)) END
 FROM home h WHERE (a.entity_id,a.attribute_type_id)=(h.entity_id,h.attribute_type_id)
)
SELECT 'USR02/home_space',entity_id,target_id IS NOT NULL,CASE WHEN target_id IS NULL THEN 'home_space_unresolved' END FROM home`

func ImportBodies(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	if err := importGraph(ctx, source, target, report, true); err != nil {
		return err
	}
	if err := Stage(ctx, source, target, guidelinesSource, `
CREATE TEMP TABLE import_b_guideline ON COMMIT DROP AS
 SELECT ids.target_id owner_id,g.guidelines_id,g.description,g.updated_at,g.links,
 CASE WHEN ids.target_id IS NULL THEN 'missing_guidelines_owner'
      WHEN g.profile_id IS NULL THEN 'missing_guidelines_profile' END refusal
 FROM jsonb_to_recordset($1::jsonb) g(owner_id uuid,owner_type text,guidelines_id uuid,profile_id uuid,
  description text,updated_at timestamptz,links jsonb)
 LEFT JOIN import_entity_ids ids ON (ids.source_table,ids.source_id)=(g.owner_type,g.owner_id);`); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, guidelinesWrite); err != nil {
		return err
	}
	return report.ReadOutcomes(ctx, target, `SELECT 'SPC02',guidelines_id,refusal IS NULL,refusal FROM import_b_guideline`)
}

func importGraph(ctx context.Context, source, target pgx.Tx, report receipt.Report, body bool) error {
	if err := Stage(ctx, source, target, graphSource, graphStage, body); err != nil {
		return err
	}
	if err := allocateSpaceIDs(ctx, target); err != nil {
		return err
	}
	if err := Mint(ctx, target, report, "import_b_space", `SELECT target_id,id,target_parent_id,'space',source_table,handle
 FROM import_b_space WHERE refusal IS NULL`); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, graphWrite+trustedOrganizations); err != nil {
		return err
	}
	// The About title is kept and each changed presentation is recorded under its source ID.
	var titleIDs []uuid.UUID
	if err := target.QueryRow(ctx, `SELECT coalesce(array_agg(id ORDER BY id),'{}')
 FROM import_b_space WHERE refusal IS NULL AND title_changed`).Scan(&titleIDs); err != nil {
		return err
	}
	titles := report["title"]
	titles.AlteredIDs = append(titles.AlteredIDs, titleIDs...)
	report["title"] = titles
	return report.ReadOutcomes(ctx, target, `
SELECT CASE source_table WHEN 'space' THEN 'SPC01' ELSE 'SPC05' END,id,refusal IS NULL,refusal FROM import_b_space
UNION ALL SELECT 'SPC04',id,refusal IS NULL,refusal FROM import_b_space WHERE source_table='space'
UNION ALL SELECT 'SPC04/promote',id,refusal IS NULL,refusal FROM import_b_space WHERE promote
UNION ALL SELECT 'SPC04/trusted_org',source_id,refusal IS NULL,refusal FROM import_b_trusted_org
UNION ALL SELECT 'SPC01/bucket_default',s.id,true,NULL
FROM import_b_space s JOIN storage_bucket b ON b.entity_id=s.target_id
WHERE s.source_max_file_size IS NOT NULL AND (s.source_max_file_size IS DISTINCT FROM b.max_file_size
 OR string_to_array(s.source_mime,',') IS DISTINCT FROM b.allowed_mime)`)
}

func allocateSpaceIDs(ctx context.Context, target pgx.Tx) error {
	_, err := target.Exec(ctx, `
WITH ordered AS (
 SELECT id,floor(extract(epoch FROM created_at)*1000)::bigint millis,
 row_number() OVER (PARTITION BY date_trunc('milliseconds',created_at) ORDER BY created_at,row_id,id)-1 ordinal
 FROM import_b_space WHERE refusal IS NULL
)
UPDATE import_b_space s SET target_id=(
 lpad(to_hex(o.millis),12,'0')||'7'||lpad(to_hex(o.ordinal>>16),3,'0')||
 '8'||lpad(to_hex(o.ordinal&65535),4,'0')||right(replace(uuidv7()::text,'-',''),11))::uuid
FROM ordered o WHERE s.id=o.id;
WITH RECURSIVE tree AS (
 SELECT id,target_id,coalesce(template_id,platform_id()) parent_id,template_id scope_id,0 depth
 FROM import_b_space WHERE parent_id IS NULL AND refusal IS NULL
 UNION ALL
 SELECT s.id,s.target_id,t.target_id,t.scope_id,t.depth+1
 FROM import_b_space s JOIN tree t ON t.id=s.parent_id
 JOIN entity_type_allowed_hierarchy h ON h.parent_type='space' AND h.child_type='space'
 WHERE s.refusal IS NULL AND (h.max_depth IS NULL OR t.depth<h.max_depth)
)
UPDATE import_b_space s SET target_parent_id=t.parent_id,authoring_scope_id=t.scope_id FROM tree t WHERE s.id=t.id;
UPDATE import_b_space SET refusal='missing_parent_or_excess_depth'
WHERE refusal IS NULL AND target_parent_id IS NULL;`)
	return err
}
