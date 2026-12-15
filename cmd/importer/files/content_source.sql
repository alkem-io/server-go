-- Read the content carriers without interpreting URLs in serialized JSON.
CREATE TEMP TABLE import_uri_inputs ON COMMIT DROP AS
 WITH choice_times(family,id,used_at) AS (
 SELECT x.family,t.id,t.used_at FROM import_post_phases p
 CROSS JOIN (VALUES ('choice','states'),('choice_set','flows')) x(family,key)
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->x.key) t(id uuid,used_at timestamptz)
 UNION ALL
 SELECT x.family,t.id,t.used_at FROM import_post_kinds p
 CROSS JOIN (VALUES ('choice','options'),('choice_set','polls')) x(family,key)
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->x.key) t(id uuid,used_at timestamptz)
 ), carriers(family,owner,id,value,encoded,uri_paths,used_at) AS (
 SELECT 'profile',p.entity_id,p.entity_id,p.description,false,NULL::jsonb,p.updated_at FROM profile p
 UNION ALL SELECT 'entity_attribute',a.entity_id,a.attribute_type_id,a.value::text,true,t.options->'reference_paths',a.updated_at
  FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 UNION ALL SELECT 'choice',s.owner_entity_id,c.id,jsonb_build_object('description',c.description,'settings',c.settings)::text,
  true,t.options->'reference_paths',ts.used_at
  FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type t ON t.id=s.attribute_type_id
  LEFT JOIN choice_times ts ON ts.family='choice' AND ts.id=c.id
 UNION ALL SELECT 'post',p.id,p.id,p.response_defaults::text,true,NULL,e.updated_at FROM post p JOIN entity e ON e.id=p.id
 UNION ALL SELECT 'space',s.id,s.id,s.settings::text,true,
  (SELECT options->'reference_paths' FROM attribute_type WHERE namespace='core' AND name='space_settings' AND kind='setting'),e.updated_at
  FROM space s JOIN entity e ON e.id=s.id
 UNION ALL SELECT 'choice_set',s.owner_entity_id,s.id,s.settings::text,true,t.options->'reference_paths',ts.used_at
  FROM choice_set s JOIN attribute_type t ON t.id=s.attribute_type_id
  LEFT JOIN choice_times ts ON ts.family='choice_set' AND ts.id=s.id
 UNION ALL SELECT 'membership_request',a.request_id,a.source_id,a.value,false,NULL,a.used_at
  FROM import_request_answers a JOIN membership_request m ON m.id=a.request_id
 UNION ALL SELECT 'membership_question',a.request_id,a.source_id,a.question,false,NULL,a.used_at
  FROM import_request_answers a JOIN membership_request m ON m.id=a.request_id
 UNION ALL SELECT 'ai_persona',a.id,a.id,a.config::text,true,NULL,e.updated_at
  FROM ai_persona a JOIN entity e ON e.id=a.id
 UNION ALL SELECT 'link',l.owner_entity_id,l.id,l.uri,false,NULL,l.created_at FROM link l
 UNION ALL SELECT 'link_description',l.owner_entity_id,l.id,l.description,false,NULL,l.created_at FROM link l
 UNION ALL SELECT 'link_title',l.owner_entity_id,l.id,l.title,false,NULL,l.created_at FROM link l
 )
 SELECT DISTINCT ON (family,owner,id) family,owner,id,value,encoded,COALESCE(uri_paths,'[]') uri_paths,used_at
 FROM carriers WHERE owner IS NOT NULL AND value IS NOT NULL ORDER BY family,owner,id,used_at NULLS LAST;

CREATE TEMP TABLE import_uri_carriers(
 family text NOT NULL, owner uuid NOT NULL, id uuid NOT NULL, source_id uuid NOT NULL
) ON COMMIT DROP;
CREATE TEMP TABLE import_uri_values(
 family text NOT NULL, owner uuid NOT NULL, id uuid NOT NULL, value text NOT NULL, PRIMARY KEY(family,owner,id)
) ON COMMIT DROP;
CREATE TEMP TABLE import_decoded_file_uses(owner_id uuid NOT NULL, file_id uuid NOT NULL, PRIMARY KEY(owner_id,file_id)) ON COMMIT DROP;
