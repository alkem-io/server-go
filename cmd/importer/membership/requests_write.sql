CREATE TEMP TABLE import_requests ON COMMIT DROP AS
 SELECT r.*,CASE WHEN r.resource_type='platform' THEN platform_id() ELSE COALESCE(s.target_id,r.resource) END canonical_resource,
 CASE WHEN e.id IS NULL OR (r.actor IS NOT NULL AND a.id IS NULL)
 OR (r.creator IS NOT NULL AND NOT r.creator_absent AND c.id IS NULL) THEN 'unloaded_endpoint' END skip
 FROM jsonb_to_recordset($1::jsonb->'requests') r(id uuid,kind text,created_at timestamptz,updated_at timestamptz,
 actor uuid,email text,creator uuid,creator_absent boolean,message text,language text,invited_to_parent boolean,
 profile_created boolean,state text,restored_initial boolean,resource uuid,resource_type text)
 -- A space resource is its regenerated target id.
 LEFT JOIN import_entity_ids s ON r.resource_type='space' AND s.source_table IN ('space','template_content_space') AND s.source_id=r.resource
 LEFT JOIN entity e ON e.id=CASE WHEN r.resource_type='platform' THEN platform_id() ELSE COALESCE(s.target_id,r.resource) END AND e.entity_type::text=r.resource_type
 LEFT JOIN entity a ON a.id=r.actor LEFT JOIN entity c ON c.id=r.creator;
-- A platform
-- invitation address is trimmed and lower-cased as legacy does before save (platform.invitation.service.ts:64-69); one
-- that then equals another on the same resource is refused, the earliest by (created_at, id) staying. Legacy keeps one
-- invitation per email and role set (getExistingPlatformInvitationForRoleSet), so an exact duplicate already in the
-- source is bug data and refused the same way.
CREATE TEMP TABLE import_invitation_emails ON COMMIT DROP AS
 SELECT id FROM import_requests WHERE kind='platform_invitation' AND email IS DISTINCT FROM lower(btrim(email));
UPDATE import_requests SET email=lower(btrim(email)) WHERE kind='platform_invitation';
UPDATE import_requests r SET skip='duplicate_invitation' FROM (SELECT id,
 row_number() OVER (PARTITION BY canonical_resource,email ORDER BY created_at,id) n
 FROM import_requests WHERE kind='platform_invitation' AND skip IS NULL) d WHERE d.id=r.id AND d.n>1;
CREATE TEMP TABLE import_request_roles(request_id uuid,ordinal bigint,definition_id uuid NOT NULL,
 role authz_credential_role NOT NULL,scope text NOT NULL,owner_resource uuid NOT NULL,owner_type text NOT NULL,
 resource uuid NOT NULL,CHECK(resource=owner_resource AND scope=owner_type)) ON COMMIT DROP;
INSERT INTO import_request_roles SELECT request_id,ordinal,definition_id,role::authz_credential_role,scope,owner_resource,owner_type,resource
 FROM jsonb_to_recordset($1::jsonb->'roles') r(request_id uuid,ordinal bigint,definition_id uuid,role text,
 scope text,owner_resource uuid,owner_type text,resource uuid,disposition text) WHERE disposition IS NULL;
CREATE TEMP TABLE import_request_answers(request_id uuid,source_id uuid,question text NOT NULL,value text NOT NULL,sort_order integer NOT NULL,used_at timestamptz) ON COMMIT DROP;
INSERT INTO import_request_answers SELECT * FROM jsonb_to_recordset($1::jsonb->'answers') a(
 request_id uuid,source_id uuid,question text,value text,sort_order integer,used_at timestamptz);
WITH creators AS MATERIALIZED (
 SELECT DISTINCT r.creator id,s.source_type,c.id core FROM import_requests r CROSS JOIN platform_actor_seed s CROSS JOIN entity c
 WHERE r.skip IS NULL AND r.creator_absent AND r.creator IS NOT NULL AND s.handle='legacy-unrecorded-creator'
 AND c.entity_type='service_actor' AND c.handle='core' AND NOT EXISTS(SELECT FROM entity e WHERE e.id=r.creator)
), entities AS (
 INSERT INTO entity(id,entity_type,parent_id,created_by) SELECT id,'parked_actor',platform_id(),core FROM creators RETURNING id
)
INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,reason)
 SELECT c.id,c.source_type,'scrub',now(),c.core,'legacy request creator absent' FROM creators c JOIN entities e USING(id);
-- The request is parented on its resource; its legacy updatedDate is entity.updated_at.
INSERT INTO entity(id,entity_type,parent_id,created_by,created_at,updated_at)
 SELECT r.id,'membership_request',r.canonical_resource,COALESCE(r.creator,m.entity_id),r.created_at,r.updated_at
 FROM import_requests r CROSS JOIN entity_marker m WHERE r.skip IS NULL AND m.name='legacy-unrecorded-creator';
INSERT INTO membership_request(id,kind,actor_id,email,state,machine,profile_created,invited_to_parent,roles,message,answers,language,decided_by)
 SELECT r.id,r.kind::authz_entity_kind,r.actor,r.email,r.state,b.machine_kind,r.profile_created,r.invited_to_parent,
 ARRAY(SELECT role FROM import_request_roles d WHERE d.request_id=r.id ORDER BY ordinal),r.message,
 CASE WHEN r.kind='membership_application' THEN COALESCE((SELECT jsonb_agg(jsonb_build_object(
 'question',a.question,'value',a.value,'sort_order',a.sort_order) ORDER BY a.sort_order) FROM import_request_answers a WHERE a.request_id=r.id),'[]') END,
 r.language,CASE
   WHEN r.kind='membership_application' AND r.state IN ('approved','rejected','archived')
     OR r.kind='membership_invitation' AND r.state IN ('accepted','rejected','archived') THEN decider.entity_id END
 FROM import_requests r CROSS JOIN entity_marker decider
 CROSS JOIN LATERAL public.authz_lifecycle_binding('membership_request',r.kind::authz_entity_kind,'state') b
 WHERE r.skip IS NULL AND decider.name='legacy-unrecorded-decider';

-- Inbox history looks up admitted request IDs by their legacy table.
INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT CASE kind WHEN 'membership_application' THEN 'application' ELSE 'invitation' END,id,id,canonical_resource
 FROM import_requests WHERE skip IS NULL AND kind IN ('membership_application','membership_invitation');
-- The addressee row beside actor_id and the lifecycle_state fact beside state.
INSERT INTO entity_reference(owner_entity_id,target_entity_id,role)
 SELECT id,actor,'addressee' FROM import_requests WHERE skip IS NULL AND actor IS NOT NULL;
INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT m.id,'membership_request','lifecycle_state',m.machine,ROW('string',NULL,NULL,m.state)::authz_scalar
 FROM membership_request m JOIN import_requests r USING(id) WHERE r.skip IS NULL AND m.state IS NOT NULL;
