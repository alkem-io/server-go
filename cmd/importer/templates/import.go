package templates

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

//go:embed defaults_source.sql
var defaultsSource string

//go:embed defaults.sql
var defaultsWrite string

func Import(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	if err := spaces.Stage(ctx, source, target, sourceSQL, `
CREATE TEMP TABLE import_b_template ON COMMIT DROP AS
 SELECT t.*,t.kind::authz_entity_kind native_kind,
        CASE WHEN t.owner_type='platform' THEN platform_id() ELSE owner.target_id END parent_id,
        CASE WHEN t.owner_type IS NULL OR (t.owner_type<>'platform' AND owner.target_id IS NULL) THEN 'missing_template_owner'
         WHEN t.owner_type='space' AND s.account_id IS NULL THEN 'template_owner_not_top_level'
         WHEN t.kind IS NULL THEN 'unknown_template_kind'
         WHEN t.profile_id IS NULL THEN 'missing_template_profile'
         WHEN t.kind='space' AND t.level IS NULL THEN 'missing_space_template_body'
         WHEN t.kind='classification' AND (t.cardinality IS NULL OR t.cardinality NOT IN ('single-select','multi-select'))
          THEN 'unknown_classification_cardinality' END refusal
 FROM jsonb_to_recordset($1::jsonb) t(id uuid,owner_id uuid,owner_type text,handle text,profile_id uuid,
   created_at timestamptz,updated_at timestamptz,kind text,level integer,response_description text,cardinality text,classification_values jsonb)
 LEFT JOIN import_entity_ids owner ON (owner.source_table,owner.source_id)=(t.owner_type,t.owner_id)
 LEFT JOIN space s ON s.id=owner.target_id;`); err != nil {
		return err
	}
	if err := spaces.Mint(ctx, target, report, "import_b_template", `SELECT id,id,parent_id,'template','template',handle
 FROM import_b_template WHERE refusal IS NULL`); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, writeSQL+`
INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT 'template',id,id,parent_id FROM import_b_template WHERE refusal IS NULL;
INSERT INTO import_profile_source(entity_id,profile_id)
 SELECT id,profile_id FROM import_b_template WHERE refusal IS NULL;`); err != nil {
		return err
	}
	if err := spaces.Stage(ctx, source, target, defaultsSource, `
CREATE TEMP TABLE import_b_template_default ON COMMIT DROP AS
 SELECT d.id,CASE WHEN d.owner_type='platform' THEN platform_id() ELSE owner.target_id END owner_id,d.slot,d.template_id,
  CASE WHEN d.owner_type IS NULL OR (d.owner_type<>'platform' AND owner.target_id IS NULL) THEN 'missing_default_owner'
       WHEN slot.slot IS NULL THEN 'unknown_default_slot'
       WHEN d.template_id IS NOT NULL AND t.id IS NULL THEN 'missing_default_template'
       WHEN t.kind<>slot.kind OR (slot.level IS NOT NULL AND (t.settings->>'level')::integer IS DISTINCT FROM slot.level)
        THEN 'wrong_default_template_kind_or_level' END refusal
 FROM jsonb_to_recordset($1::jsonb) d(id uuid,owner_id uuid,owner_type text,template_id uuid,slot text)
 LEFT JOIN import_entity_ids owner ON (owner.source_table,owner.source_id)=(d.owner_type,d.owner_id)
 LEFT JOIN template_slot slot ON slot.slot=d.slot AND slot.owner_type::text=d.owner_type
 LEFT JOIN template t ON t.id=d.template_id;`+defaultsWrite); err != nil {
		return err
	}
	return report.ReadOutcomes(ctx, target, `
SELECT 'TPL01',id,refusal IS NULL,refusal FROM import_b_template
UNION ALL SELECT 'SPC03',id,refusal IS NULL AND template_id IS NOT NULL,refusal FROM import_b_template_default`)
}
