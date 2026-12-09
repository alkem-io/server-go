CREATE TEMP TABLE import_b_ai_server ON COMMIT DROP AS
 SELECT s.*,e.id target_id
 FROM jsonb_to_recordset($1::jsonb->'servers') s(id uuid,created_at timestamptz,updated_at timestamptz)
 CROSS JOIN entity e WHERE e.entity_type='ai_server';
CREATE TEMP TABLE import_b_persona ON COMMIT DROP AS
 SELECT p.id,p.created_at,p.updated_at,p.engine,p.config,p.ingested_at,p.secret_id,p.ciphertext,
 CASE WHEN p.refusal IS NOT NULL THEN p.refusal
  WHEN p.server_id IS NOT NULL AND srv.id IS NULL THEN 'missing_legacy_ai_server'
  WHEN engine.name IS NULL THEN 'unknown_persona_engine' END refusal
 FROM jsonb_to_recordset($1::jsonb->'personas') p(id uuid,server_id uuid,created_at timestamptz,updated_at timestamptz,
  engine text,config jsonb,ingested_at timestamptz,secret_id uuid,ciphertext text,refusal text)
 LEFT JOIN import_b_ai_server srv ON srv.id=p.server_id LEFT JOIN ai_engine engine ON engine.name=p.engine;
CREATE TEMP TABLE import_b_kb ON COMMIT DROP AS
 SELECT k.*,NULL::uuid vc_id,NULL::text refusal
 FROM jsonb_to_recordset($1::jsonb->'knowledge_bases') k(id uuid,profile_id uuid,created_at timestamptz,updated_at timestamptz);
CREATE TEMP TABLE import_b_vc ON COMMIT DROP AS
 SELECT v.*,discovery.scope::discovery_scope,discovery.who_may_read,
 CASE v.knowledge_type WHEN 'alkemio-space' THEN 'space' WHEN 'alkemio-knowledge-base' THEN 'space'
  WHEN 'website' THEN 'external' WHEN 'none' THEN 'none' WHEN 'other' THEN 'other' END knowledge_kind,
 CASE v.knowledge_type WHEN 'alkemio-knowledge-base' THEN v.kb_id WHEN 'alkemio-space' THEN src.target_id END knowledge_entity_id,
 CASE WHEN v.handle IS NOT NULL AND
   row_number() OVER (PARTITION BY v.handle ORDER BY v.created_at,v.id)>1 THEN 'duplicate_platform_handle'
  WHEN a.id IS NULL THEN 'missing_vc_account'
  WHEN v.profile_id IS NULL OR v.handle IS NULL THEN 'missing_vc_actor_profile'
  WHEN p.id IS NULL OR p.refusal IS NOT NULL THEN 'unavailable_vc_persona'
  WHEN k.id IS NULL OR k.profile_id IS NULL THEN 'missing_vc_owned_knowledge_base'
  WHEN discovery.scope IS NULL THEN 'unknown_vc_visibility'
  WHEN v.knowledge_type='alkemio-space' AND src.target_id IS NULL THEN 'missing_vc_knowledge_space'
  WHEN v.knowledge_type NOT IN ('alkemio-space','alkemio-knowledge-base','website','none','other') THEN 'unknown_vc_knowledge_type'
  WHEN v.knowledge_type='website' AND nullif(v.knowledge_id,'') IS NOT NULL THEN 'unmapped_website_source'
  WHEN v.data_access_mode NOT IN ('none','space_profile','space_profile_and_contents') OR
   NOT(v.interaction_modes <@ ARRAY['discussion-tagging']) THEN 'unknown_vc_settings' END refusal
 FROM jsonb_to_recordset($1::jsonb->'contributors') v(id uuid,parent_id uuid,profile_id uuid,handle text,created_at timestamptz,
  updated_at timestamptz,persona_id uuid,kb_id uuid,knowledge_type text,knowledge_id text,knowledge_description text,
  listed boolean,visibility text,promote boolean,data_access_mode text,interaction_modes text[],
  prompt_graph_editing_enabled jsonb,contents_visible jsonb)
 LEFT JOIN account a ON a.id=v.parent_id LEFT JOIN import_b_kb k ON k.id=v.kb_id
 LEFT JOIN import_b_persona p ON p.id=v.persona_id
 LEFT JOIN import_entity_ids src ON src.source_table='space' AND
  src.source_id=CASE WHEN pg_input_is_valid(v.knowledge_id,'uuid') THEN v.knowledge_id::uuid END
 LEFT JOIN (VALUES ('public','public','everyone'),('account','own_organization','host_community'),
                   ('hidden','direct_link','admins_only')) discovery(legacy,scope,who_may_read) ON discovery.legacy=v.visibility;
UPDATE import_b_vc v SET refusal='ambiguous_knowledge_base_owner'
WHERE v.refusal IS NULL AND (SELECT count(*) FROM import_b_vc other WHERE other.kb_id=v.kb_id)>1;
UPDATE import_b_kb k SET vc_id=v.id FROM import_b_vc v WHERE v.kb_id=k.id AND v.refusal IS NULL;
UPDATE import_b_kb SET refusal='unavailable_knowledge_base_owner' WHERE vc_id IS NULL;
UPDATE import_b_persona p SET refusal='dependent_of_refused_vc'
 WHERE p.refusal IS NULL AND EXISTS(SELECT FROM import_b_vc v WHERE v.persona_id=p.id)
 AND NOT EXISTS(SELECT FROM import_b_vc v WHERE v.persona_id=p.id AND v.refusal IS NULL);
CREATE TEMP TABLE import_b_assistant ON COMMIT DROP AS
 SELECT * FROM jsonb_to_recordset($1::jsonb->'assistants') a(id uuid,profile_id uuid,handle text,created_at timestamptz,
  updated_at timestamptz,capabilities jsonb);
CREATE TEMP TABLE import_b_assistant_capability ON COMMIT DROP AS
 SELECT a.id,c.id value_id,v.ordinality-1 sort_order,a.created_at,
  CASE WHEN c.id IS NULL AND (v.capability='update_whiteboard_content' OR v.enabled) THEN 'undeclared_assistant_capability' END refusal
 FROM import_b_assistant a
 CROSS JOIN LATERAL ROWS FROM(jsonb_to_recordset(a.capabilities) AS (capability text,enabled boolean)) WITH ORDINALITY v
 LEFT JOIN attribute_type t ON (t.namespace,t.name)=('core','assistant_capabilities')
 LEFT JOIN choice_set s ON s.attribute_type_id=t.id AND s.owner_entity_id IS NULL AND s.name='default'
 LEFT JOIN choice c ON c.choice_set_id=s.id AND c.value=v.capability AND v.enabled;
