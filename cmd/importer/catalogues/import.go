package catalogues

import (
	"context"
	_ "embed"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/spaces"
)

//go:embed source.sql
var sourceSQL string

//go:embed write.sql
var writeSQL string

//go:embed suffix_packs.sql
var suffixPacksSQL string

//go:embed references_source.sql
var referencesSource string

//go:embed references.sql
var referencesWrite string

func Import(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	if err := spaces.Stage(ctx, source, target, sourceSQL, `
CREATE TEMP TABLE import_b_catalogue ON COMMIT DROP AS
 SELECT c.id,c.parent_id,c.type::authz_entity_type type,c.handle,c.profile_id,c.created_at,c.updated_at,c.listed,c.promote,
  c.subdomain,c.mode,c.status_filter,c.pack_collision,d.scope::discovery_scope discovery_scope,
  c.type='innovation_pack' AND c.duplicate_handle IS TRUE AS suffix_pack,
  CASE WHEN c.type='innovation_hub' AND c.duplicate_handle THEN 'duplicate_platform_handle'
       WHEN a.id IS NULL THEN 'missing_catalogue_account' WHEN c.profile_id IS NULL THEN 'missing_catalogue_profile'
       WHEN d.scope IS NULL THEN 'unknown_catalogue_visibility' END refusal,
  CASE WHEN c.type='innovation_hub' AND (c.mode NOT IN ('list','visibility')
    OR (c.status_filter IS NOT NULL AND (c.mode<>'visibility' OR c.status_filter NOT IN ('active','archived','demo','inactive'))))
    THEN 'invalid_hub_selection' END selection_refusal
 FROM jsonb_to_recordset($1::jsonb->'catalogues') c(id uuid,parent_id uuid,type text,handle text,profile_id uuid,created_at timestamptz,
  updated_at timestamptz,listed boolean,promote boolean,visibility text,subdomain text,mode text,status_filter text,
  duplicate_handle boolean,pack_collision boolean)
 LEFT JOIN account a ON a.id=c.parent_id
 LEFT JOIN (VALUES ('public','public'),('account','own_organization'),('hidden','direct_link')) d(legacy,scope)
  ON d.legacy=c.visibility;
CREATE TEMP TABLE import_b_pack_source_handle ON COMMIT DROP AS
 SELECT handle FROM jsonb_array_elements_text($1::jsonb->'pack_handles') h(handle);`); err != nil {
		return err
	}
	if err := spaces.Mint(ctx, target, report, "import_b_catalogue", `SELECT id,id,parent_id,type::text,type::text,handle
 FROM import_b_catalogue WHERE refusal IS NULL AND NOT suffix_pack`); err != nil {
		return err
	}
	rows, err := target.Query(ctx, suffixPacksSQL)
	if err != nil {
		return err
	}
	changes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[receipt.URLChange])
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		count := int64(len(changes))
		suffixed := receipt.Count{Read: count, Written: count, URLChanges: changes}
		changed := report["handle/served_url"]
		for _, change := range changes {
			suffixed.AlteredIDs = append(suffixed.AlteredIDs, change.SourceID)
			changed.AlteredIDs = append(changed.AlteredIDs, change.SourceID)
		}
		report["HUB01/handle_suffixed"] = suffixed
		report["handle/served_url"] = changed
	}
	if _, err := target.Exec(ctx, writeSQL+`
INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT type::text,id,id,parent_id FROM import_b_catalogue WHERE refusal IS NULL;
INSERT INTO import_profile_source(entity_id,profile_id)
 SELECT id,profile_id FROM import_b_catalogue WHERE refusal IS NULL;`); err != nil {
		return err
	}
	return report.ReadOutcomes(ctx, target, `
SELECT 'HUB01',id,refusal IS NULL,refusal FROM import_b_catalogue
UNION ALL SELECT 'HUB01/handle_collision',id,refusal IS NULL,refusal FROM import_b_catalogue WHERE pack_collision
UNION ALL SELECT 'HUB01/promote',id,refusal IS NULL,refusal FROM import_b_catalogue WHERE promote
UNION ALL SELECT 'HUB01/selection',id,selection_refusal IS NULL,selection_refusal FROM import_b_catalogue
 WHERE type='innovation_hub' AND refusal IS NULL`)
}

func ImportReferences(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	if err := spaces.Stage(ctx, source, target, referencesSource, `
CREATE TEMP TABLE import_b_hub_item ON COMMIT DROP AS
 SELECT hub.target_id owner_id,item.target_id,i.owner_id source_id,i.sort_order,
 CASE WHEN hub.target_id IS NULL THEN 'missing_hub' WHEN item.target_id IS NULL THEN 'missing_hub_item'
 WHEN row_number() OVER (PARTITION BY i.owner_id,i.kind,i.target_id ORDER BY i.sort_order)>1 THEN 'duplicate_hub_item' END refusal
 FROM jsonb_to_recordset($1::jsonb) i(owner_id uuid,kind text,target_id uuid,sort_order integer)
 LEFT JOIN import_entity_ids hub ON hub.source_table='innovation_hub' AND hub.source_id=i.owner_id
 LEFT JOIN import_entity_ids item ON (item.source_table,item.source_id)=(i.kind,i.target_id);`+referencesWrite); err != nil {
		return err
	}
	return report.ReadOutcomes(ctx, target, `SELECT 'HUB01/items',source_id,refusal IS NULL,refusal FROM import_b_hub_item`)
}
