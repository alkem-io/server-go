-- Scopes, and subjects that are spaces, take the regenerated space ids.
CREATE TEMP TABLE import_activity ON COMMIT DROP AS
 SELECT a.id,a.row_id,a.type,a.actor,a.absent,COALESCE(sm.target_id,a.subject) subject,cm.target_id scope,a.message,a.visibility,a.created_at,
  a.source_subject,COALESCE(a.scope,a.collaboration) source_scope
 FROM jsonb_to_recordset($1::jsonb->'rows') a(id uuid,row_id bigint,type text,actor uuid,absent boolean,subject uuid,source_subject uuid,scope uuid,collaboration uuid,
 message text,visibility boolean,created_at timestamptz)
 LEFT JOIN import_entity_ids sm ON sm.source_id=a.subject AND sm.source_table IN ('space','template_content_space')
 LEFT JOIN import_entity_ids cm ON cm.source_id=a.scope AND cm.source_table IN ('space','template_content_space');
-- An actor absent from the source actors keeps its UUID as a parked actor.
CREATE TEMP TABLE import_missing_users ON COMMIT DROP AS
 SELECT DISTINCT actor id,'legacy activity actor absent'::text reason FROM import_activity a
 WHERE a.absent AND NOT EXISTS(SELECT FROM entity e WHERE e.id=a.actor);
