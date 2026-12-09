-- A saved image or typed file use owns its file. A pasted locator may point to another owner's file.
CREATE TEMP TABLE import_uri_carriers ON COMMIT DROP AS
 WITH choice_times(family,id,used_at) AS (
 SELECT x.family,t.id,t.used_at FROM import_post_phases p
 CROSS JOIN (VALUES ('choice','states'),('choice_set','flows')) x(family,key)
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->x.key) t(id uuid,used_at timestamptz)
 UNION ALL
 SELECT x.family,t.id,t.used_at FROM import_post_kinds p
 CROSS JOIN (VALUES ('choice','options'),('choice_set','polls')) x(family,key)
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->x.key) t(id uuid,used_at timestamptz)
 ), carriers(family,owner,id,value,inline_text,uri_value,uri_paths,used_at) AS (
 SELECT 'profile',p.entity_id,p.entity_id,p.description,p.description,NULL::jsonb,NULL::jsonb,p.updated_at FROM profile p
 UNION ALL SELECT 'entity_attribute',a.entity_id,a.attribute_type_id,a.value::text,
  CASE WHEN t.kind='section' THEN a.value::text END,a.value,t.options->'reference_paths',a.updated_at
  FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 UNION ALL SELECT 'choice',s.owner_entity_id,c.id,to_jsonb(c)::text,c.description,c.settings,t.options->'reference_paths',ts.used_at
  FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type t ON t.id=s.attribute_type_id
  LEFT JOIN choice_times ts ON ts.family='choice' AND ts.id=c.id
 UNION ALL SELECT 'post',p.id,p.id,p.response_defaults::text,p.response_defaults::text,NULL,NULL,e.updated_at FROM post p JOIN entity e ON e.id=p.id
 UNION ALL SELECT 'space',s.id,s.id,s.settings::text,NULL,s.settings,
  (SELECT options->'reference_paths' FROM attribute_type WHERE namespace='core' AND name='space_settings' AND kind='setting'),e.updated_at
  FROM space s JOIN entity e ON e.id=s.id
 UNION ALL SELECT 'choice_set',s.owner_entity_id,s.id,s.settings::text,NULL,s.settings,t.options->'reference_paths',ts.used_at
  FROM choice_set s JOIN attribute_type t ON t.id=s.attribute_type_id
  LEFT JOIN choice_times ts ON ts.family='choice_set' AND ts.id=s.id
 UNION ALL SELECT 'membership_request',a.request_id,a.source_id,a.value,a.value,NULL,NULL,a.used_at
  FROM import_request_answers a JOIN membership_request m ON m.id=a.request_id
 UNION ALL SELECT 'ai_persona',a.id,a.id,a.config::text,a.config::text,NULL,NULL,e.updated_at
  FROM ai_persona a JOIN entity e ON e.id=a.id
 UNION ALL SELECT 'link',l.owner_entity_id,l.id,l.uri,l.uri,NULL,NULL,l.created_at FROM link l WHERE l.file_id IS NULL
 UNION ALL SELECT 'link_description',l.owner_entity_id,l.id,l.description,l.description,NULL,NULL,l.created_at FROM link l
 ), pattern AS (
 SELECT pattern url,'(!\[[^]\n]*\]\(<?'||pattern||'[^)\n]*\))' image FROM import_legacy_locator
 ), occurrences AS (
 SELECT c.family,c.owner,c.id,c.value,mark.old_token,mark.locator,mark.source_id,c.used_at,
  CASE WHEN c.family='link' THEN 'link_upload' ELSE mark.carrier_kind END carrier_kind
 FROM carriers c CROSS JOIN pattern p
 CROSS JOIN LATERAL (
  SELECT c.inline_text AS text,false typed
  UNION ALL SELECT value::text,true FROM blueprint_uri_values(c.uri_value,c.uri_paths) value
 ) content
 CROSS JOIN LATERAL (
  SELECT m[1] old_token,m[2] locator,m[3]::uuid source_id,'markdown_image' carrier_kind
  FROM regexp_matches(content.text,p.image,'g') m WHERE NOT content.typed AND c.family<>'link'
  UNION ALL
  SELECT m[1],m[1],m[2]::uuid,CASE WHEN content.typed THEN 'attachment' ELSE 'markdown_link' END
  FROM regexp_matches(regexp_replace(content.text,p.image,'','g'),p.url,'g') m
 ) mark
 WHERE c.owner IS NOT NULL AND (c.family<>'link' OR
   (starts_with(c.value,mark.locator) AND substring(c.value FROM length(mark.locator)+1 FOR 1) IN ('','/','?','#')))
 )
 SELECT DISTINCT o.*,entity_bucket(o.owner) bucket FROM occurrences o;

INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT source_id,owner,bucket,used_at,carrier_kind FROM import_uri_carriers WHERE bucket IS NOT NULL;
