-- FIL04: a captured media key resolves to one original source file within the admitted room.
CREATE TEMP TABLE import_history_media ON COMMIT DROP AS
 SELECT s.event_id,m.source_id
 FROM jsonb_to_recordset($1::jsonb->'events') s(event_id text,media_key text,refusal text,redacted boolean)
 CROSS JOIN LATERAL (
  SELECT min(f.source_id::text)::uuid source_id
  FROM jsonb_to_recordset($2::jsonb) f(source_id uuid,media_key text) WHERE f.media_key=s.media_key HAVING count(*)=1
 ) m
 WHERE s.refusal IS NULL AND NOT s.redacted;

CREATE TEMP TABLE import_history_staging_refs ON COMMIT DROP AS
 SELECT value media_key FROM jsonb_array_elements_text($1::jsonb->'staging_refs');

CREATE TEMP TABLE import_history_staged_origins ON COMMIT DROP AS
 SELECT source_id,media_key FROM jsonb_to_recordset($3::jsonb) s(source_id uuid,media_key text);
