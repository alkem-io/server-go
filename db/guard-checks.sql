\set ON_ERROR_STOP on
-- every named check goes through assert_ok: false or NULL raises (psql stops, the gate fails); true emits "ok <name>"
CREATE OR REPLACE FUNCTION assert_ok(p_name text, p_ok boolean) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  IF p_ok IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %', p_name; END IF;
  RAISE NOTICE USING MESSAGE = 'ok ' || p_name;
END $$;
BEGIN;
-- A declared path cannot occupy a namespace used by another value.
WITH meta_paths AS (
  SELECT id, namespace || '.' || name AS path FROM attribute_type
)
SELECT assert_ok('declared_meta_paths_do_not_overlap', NOT EXISTS (
  SELECT FROM meta_paths a JOIN meta_paths b ON a.id <> b.id
    AND (a.path = b.path OR starts_with(b.path, a.path || '.'))));
-- about_title per db/seed/types/entity_type_config.tsv (account, forum, forum_category min 1; room optional).
DO $$ DECLARE a uuid;
BEGIN
 SELECT id INTO STRICT a FROM attribute_type WHERE namespace='core' AND name='platform_settings';
 BEGIN
  UPDATE entity_attribute SET updated_by=NULL WHERE entity_id=platform_id() AND attribute_type_id=a;
  RAISE EXCEPTION 'attribute updater accepted NULL';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 BEGIN
  UPDATE entity_attribute SET updated_by=uuidv7() WHERE entity_id=platform_id() AND attribute_type_id=a;
  RAISE EXCEPTION 'attribute updater accepted a missing entity';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 -- the platform settings rows are updated by the core service actor (db/seed/platform/entity_attribute.tsv)
 IF EXISTS(SELECT FROM entity_attribute WHERE entity_id=platform_id() AND updated_by<>'00000000-0000-0000-0000-00000000000b') THEN
  RAISE EXCEPTION 'platform seed updater differs from the core service actor'; END IF;
 RAISE NOTICE 'ok about_attribute_updater_required';
END $$;

-- Before any catalog specialization exists, its creation transaction still
-- classifies the boundary and rejects an untyped body. The failed block rolls back.
DO $$ DECLARE t uuid;
BEGIN
  BEGIN
    t:=create_entity_with_profile('template',platform_id(),NULL,'Pending catalog',p_created_by=>'00000000-0000-0000-0000-00000000000b');
    INSERT INTO entity(entity_type,parent_id,created_by) VALUES('space',t,'00000000-0000-0000-0000-00000000000b');
    RAISE EXCEPTION 'bare catalog admitted an untyped body';
  EXCEPTION WHEN SQLSTATE 'AKM05' THEN NULL; END;
  RAISE NOTICE 'ok template_pre_specialization_boundary';
END $$;
-- post_kind.handler is gone (the kind's Go handler is registered under its kind in internal/kind);
-- task_handler_declared left with it.
SELECT assert_ok('link_content_selection_declared', NOT EXISTS (
  SELECT 1 FROM post_kind WHERE content_table='link' AND
    (jsonb_typeof(options->'content') IS DISTINCT FROM 'object'
     OR (options#>>'{content,role}') IS NULL
     OR NOT EXISTS(SELECT FROM attribute_type role WHERE role.kind='link_role' AND role.namespace='core.link_role'
       AND role.name=post_kind.options#>>'{content,role}' AND role.id=ANY(public.blueprint_link_roles()))
     -- No content min/max (one-to-one with code)
     OR options#>'{content}' ?| ARRAY['min','max'])));
SAVEPOINT account_floor_fixture;
DO $$ DECLARE ids jsonb; acc uuid; base uuid; replacement uuid; owner_id uuid;
BEGIN
  ids:=create_user_graph('floor-probe','floor-probe@example.test','Floor','Probe','Floor probe');
  acc:=(ids->>'account_id')::uuid;
  SELECT plan_id INTO base FROM plan_assignment WHERE target_entity_id=acc;
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent DEFERRED;
  BEGIN
    UPDATE license_plan SET scope='space' WHERE id=base;
    SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
    RAISE EXCEPTION 'last account plan rescoped';
  EXCEPTION WHEN SQLSTATE 'AKL02' THEN NULL; END;
  RAISE NOTICE 'ok account_floor_scope';
  BEGIN
    UPDATE license_plan SET auto_assign_to='{}' WHERE scope='account';
    PERFORM create_user_graph('missing-base','missing-base@example.test','Missing','Base','Missing base');
    RAISE EXCEPTION 'creation without configured base succeeded';
  EXCEPTION WHEN SQLSTATE 'AKL01' THEN NULL; END;
  RAISE NOTICE 'ok account_floor_creation_config';
  acc:=(ids->>'account_id')::uuid;

  INSERT INTO license_plan(name,scope) VALUES('Floor replacement','account') RETURNING id INTO replacement;
  DELETE FROM plan_assignment WHERE target_entity_id=acc;
  INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(replacement,acc);
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent DEFERRED;
  RAISE NOTICE 'ok account_floor_atomic_replace';
END $$;
ROLLBACK TO SAVEPOINT account_floor_fixture;
RELEASE SAVEPOINT account_floor_fixture;
-- Fixture rows carry required creators: a user creates itself, an account is its owner's, other rows the core service actor.
INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000010','user','00000000-0000-0000-0000-000000000001','alice','00000000-0000-0000-0000-000000000010');
INSERT INTO "user"(id,email) VALUES ('00000000-0000-0000-0000-000000000010','a@x');
SELECT set_config('app.requester','00000000-0000-0000-0000-000000000010',true);
SELECT set_write_actor('00000000-0000-0000-0000-000000000010');
INSERT INTO entity (id, entity_type, parent_id, created_by) VALUES ('00000000-0000-0000-0000-000000000011','account','00000000-0000-0000-0000-000000000010','00000000-0000-0000-0000-000000000010');
INSERT INTO account(id) VALUES ('00000000-0000-0000-0000-000000000011');
SELECT assign_account_base_plans('00000000-0000-0000-0000-000000000011');
INSERT INTO credential (actor_id, role, resource_id) VALUES ('00000000-0000-0000-0000-000000000010','owner','00000000-0000-0000-0000-000000000011');
-- root space under account
INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000020','space','00000000-0000-0000-0000-000000000001','my-space','00000000-0000-0000-0000-00000000000b');
INSERT INTO space(id, account_id) VALUES ('00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-000000000011'); -- switches are facts (below)
-- nested space must NOT carry account_id
INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000021','space','00000000-0000-0000-0000-000000000020','sub','00000000-0000-0000-0000-00000000000b');
DO $$ BEGIN
  INSERT INTO space(id, account_id) VALUES ('00000000-0000-0000-0000-000000000021','00000000-0000-0000-0000-000000000011');
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;   -- hosting is checked at commit; force it here
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKS01' THEN RAISE NOTICE 'ok AKS01'; END $$;
INSERT INTO space(id) VALUES ('00000000-0000-0000-0000-000000000021');
-- Three space levels are allowed; a fourth is refused.
INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000022','space','00000000-0000-0000-0000-000000000021','s3','00000000-0000-0000-0000-00000000000b');
INSERT INTO space(id) VALUES ('00000000-0000-0000-0000-000000000022');
-- The fixture spaces' facts: type defaults, private, switches off, the top level active (db/seed/attributes/fact_type.tsv).
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT s.id,'space',f.fact_id,COALESCE(f.default_value,CASE f.fact_id WHEN 'parent_rights_policy' THEN ROW('string',NULL,NULL,'closed')::public.authz_scalar
   WHEN 'visibility' THEN ROW('string',NULL,NULL,'active')::public.authz_scalar ELSE ROW('boolean',false,NULL,NULL)::public.authz_scalar END)
 FROM entity s JOIN fact_type f ON f.entity_type='space' AND f.fact_id<>'membership_policy' AND (f.fact_id<>'visibility' OR s.parent_id=platform_id())
 WHERE s.id IN ('00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-000000000021','00000000-0000-0000-0000-000000000022');
DO $$ BEGIN
  INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000023','space','00000000-0000-0000-0000-000000000022','s4','00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'fourth space level accepted';
EXCEPTION WHEN SQLSTATE 'AKH04' THEN RAISE NOTICE 'ok AKH04 (space depth)'; END $$;
-- illegal hierarchy: document under space
DO $$ BEGIN
  INSERT INTO entity (entity_type, parent_id, created_by) VALUES ('room','00000000-0000-0000-0000-000000000010','00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKH02' THEN RAISE NOTICE 'ok AKH02'; END $$;
-- stages choice set owned by space
INSERT INTO choice_set (id, attribute_type_id, owner_entity_id) SELECT '00000000-0000-0000-0000-000000000030', id, '00000000-0000-0000-0000-000000000020' FROM attribute_type WHERE namespace='core' AND name='stage';
INSERT INTO choice (id, choice_set_id, value, sort_order) VALUES ('00000000-0000-0000-0000-000000000031','00000000-0000-0000-0000-000000000030','Home',0),('00000000-0000-0000-0000-000000000032','00000000-0000-0000-0000-000000000030','Community',1);
UPDATE space SET current_stage_id='00000000-0000-0000-0000-000000000031' WHERE id='00000000-0000-0000-0000-000000000020';
-- post with poll content and post responses
INSERT INTO entity (id, entity_type, parent_id, created_by) VALUES ('00000000-0000-0000-0000-000000000040','post','00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-00000000000b');
INSERT INTO post (id, stage_id, content_kind, response_kind) VALUES ('00000000-0000-0000-0000-000000000040','00000000-0000-0000-0000-000000000031','poll','text');
INSERT INTO label (entity_id, value_id) VALUES ('00000000-0000-0000-0000-000000000040','00000000-0000-0000-0000-000000000031');
-- poll options per-actor; vote without actor rejected; vote ok
INSERT INTO choice_set (id, attribute_type_id, owner_entity_id, settings) SELECT '00000000-0000-0000-0000-000000000050', id, '00000000-0000-0000-0000-000000000040', '{"cardinality":{"max":1}}' FROM attribute_type WHERE namespace='core' AND name='poll_option';
SELECT assert_ok('poll_option_accepts_poll',EXISTS (
  SELECT FROM choice_set s JOIN attribute_type t ON t.id=s.attribute_type_id JOIN post p ON p.id=s.owner_entity_id
  WHERE t.namespace='core' AND t.name='poll_option' AND p.content_kind='poll'));
INSERT INTO choice (id, choice_set_id, value, sort_order) VALUES ('00000000-0000-0000-0000-000000000051','00000000-0000-0000-0000-000000000050','Yes',0),('00000000-0000-0000-0000-000000000052','00000000-0000-0000-0000-000000000050','No',1);
DO $$ BEGIN
  INSERT INTO label (entity_id, value_id) VALUES ('00000000-0000-0000-0000-000000000040','00000000-0000-0000-0000-000000000051');
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKC01' THEN RAISE NOTICE 'ok AKC01'; END $$;
INSERT INTO label (entity_id, value_id, actor_id) VALUES ('00000000-0000-0000-0000-000000000040','00000000-0000-0000-0000-000000000051','00000000-0000-0000-0000-000000000010');
-- response post: kind must match parent's response_kind; responses cannot have responses
INSERT INTO entity (id, entity_type, parent_id, created_by) VALUES ('00000000-0000-0000-0000-000000000041','post','00000000-0000-0000-0000-000000000040','00000000-0000-0000-0000-00000000000b');
DO $$ BEGIN
  INSERT INTO post (id, content_kind) VALUES ('00000000-0000-0000-0000-000000000041','document');
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKP02' THEN RAISE NOTICE 'ok AKP02'; END $$;
INSERT INTO post (id, content_kind) VALUES ('00000000-0000-0000-0000-000000000041','text');
DO $$ BEGIN
  INSERT INTO choice_set (attribute_type_id, owner_entity_id)
  SELECT id,'00000000-0000-0000-0000-000000000041' FROM attribute_type WHERE namespace='core' AND name='poll_option';
  RAISE EXCEPTION 'poll option choice set accepted a non-poll post';
EXCEPTION WHEN SQLSTATE 'AKV03' THEN RAISE NOTICE 'ok poll_option_refuses_non_poll'; END $$;
DO $$ BEGIN
  INSERT INTO entity (entity_type, parent_id, created_by) VALUES ('post','00000000-0000-0000-0000-000000000041','00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKH04' THEN RAISE NOTICE 'ok AKH04 (response depth)'; END $$;
-- Equal type/parent/handle collides; different types and different parents have separate keys.
DO $$ BEGIN
  INSERT INTO entity (entity_type, parent_id, handle, created_by) VALUES ('space','00000000-0000-0000-0000-000000000001','my-space','00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN unique_violation THEN RAISE NOTICE 'ok same_type_parent_namespace'; END $$;
INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000025','space','00000000-0000-0000-0000-000000000021','my-space','00000000-0000-0000-0000-00000000000b');
INSERT INTO space(id) VALUES ('00000000-0000-0000-0000-000000000025');
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) SELECT '00000000-0000-0000-0000-000000000025','space',fact_id,value
 FROM entity_fact WHERE entity_id='00000000-0000-0000-0000-000000000021'; -- same facts as its sibling subspace
DO $$ BEGIN
  UPDATE entity SET parent_id='00000000-0000-0000-0000-000000000022' WHERE id='00000000-0000-0000-0000-000000000025';
  RAISE EXCEPTION 'single-node move created a fourth space level';
EXCEPTION WHEN SQLSTATE 'AKH04' THEN RAISE NOTICE 'ok AKH04 (space leaf reparent depth)'; END $$;
-- conversions: nested → root needs account in the same tx (deferred check); root without account fails at check time
DO $$ BEGIN
  UPDATE entity SET parent_id='00000000-0000-0000-0000-000000000001' WHERE id='00000000-0000-0000-0000-000000000022';
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKS02' THEN RAISE NOTICE 'ok AKS02 on reparent'; END $$;
DO $$ BEGIN
  UPDATE entity SET parent_id='00000000-0000-0000-0000-000000000001', handle='s3-root' WHERE id='00000000-0000-0000-0000-000000000022';
  UPDATE space SET account_id='00000000-0000-0000-0000-000000000011' WHERE id='00000000-0000-0000-0000-000000000022';
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  RAISE NOTICE 'ok conversion nested→root';
  RAISE EXCEPTION 'rollback' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- Historical credentials for subsequent physical checks.
INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000012','user','00000000-0000-0000-0000-000000000001','bob','00000000-0000-0000-0000-000000000012'),('00000000-0000-0000-0000-000000000013','user','00000000-0000-0000-0000-000000000001','carol','00000000-0000-0000-0000-000000000013');
INSERT INTO "user"(id,email) VALUES ('00000000-0000-0000-0000-000000000012','b@x'),('00000000-0000-0000-0000-000000000013','c@x');
INSERT INTO credential (actor_id, resource_id, role) VALUES ('00000000-0000-0000-0000-000000000010','00000000-0000-0000-0000-000000000020','member'),('00000000-0000-0000-0000-000000000012','00000000-0000-0000-0000-000000000020','member');
INSERT INTO credential (actor_id, resource_id, role) VALUES ('00000000-0000-0000-0000-000000000010','00000000-0000-0000-0000-000000000020','lead'),('00000000-0000-0000-0000-000000000012','00000000-0000-0000-0000-000000000020','lead');
DO $$ BEGIN
  INSERT INTO credential(actor_id,resource_id,role) VALUES('00000000-0000-0000-0000-000000000013','00000000-0000-0000-0000-000000000020','no-such-role');
  RAISE EXCEPTION 'unknown credential relation accepted';
EXCEPTION WHEN invalid_text_representation THEN RAISE NOTICE 'ok unknown_credential_relation_decode_refused'; END $$;
-- stage must belong to the post's container (task column of another post rejected)
INSERT INTO entity (id, entity_type, parent_id, created_by) VALUES ('00000000-0000-0000-0000-000000000045','post','00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-00000000000b');
INSERT INTO post (id, content_kind, response_kind) VALUES ('00000000-0000-0000-0000-000000000045','text','task');
INSERT INTO choice_set (id, attribute_type_id, owner_entity_id) SELECT '00000000-0000-0000-0000-000000000080', id, '00000000-0000-0000-0000-000000000045' FROM attribute_type WHERE name='stage';
INSERT INTO choice (id, choice_set_id, value) VALUES ('00000000-0000-0000-0000-000000000081','00000000-0000-0000-0000-000000000080','To do');
DO $$ BEGIN
  UPDATE post SET stage_id='00000000-0000-0000-0000-000000000081' WHERE id='00000000-0000-0000-0000-000000000040';
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKV02' THEN RAISE NOTICE 'ok AKV02 (stage owner)'; END $$;
-- delete a stage: posts reflow to the remaining stage
DELETE FROM choice WHERE id='00000000-0000-0000-0000-000000000031';
SELECT assert_ok('reflow_ok', (SELECT stage_id FROM post WHERE id='00000000-0000-0000-0000-000000000040') = '00000000-0000-0000-0000-000000000032');
-- standalone document under a user (no post), with its own room
INSERT INTO entity (id, entity_type, parent_id,handle,created_by) VALUES ('00000000-0000-0000-0000-000000000060','document','00000000-0000-0000-0000-000000000010','guard-document-060','00000000-0000-0000-0000-00000000000b');
INSERT INTO document (id, doc_type, role) VALUES ('00000000-0000-0000-0000-000000000060','excalidraw','standalone');
INSERT INTO entity (id, entity_type, parent_id, created_by) VALUES ('00000000-0000-0000-0000-000000000062','room','00000000-0000-0000-0000-000000000060','00000000-0000-0000-0000-00000000000b');
INSERT INTO room (id, kind) VALUES ('00000000-0000-0000-0000-000000000062','comments');
-- lifecycle: only declared transitions
SELECT create_membership_request('00000000-0000-0000-0000-000000000070','00000000-0000-0000-0000-000000000020','membership_application','00000000-0000-0000-0000-000000000010',NULL,'{}'::public.authz_credential_role[],NULL,NULL,NULL,'00000000-0000-0000-0000-000000000010',now(),NULL,NULL); -- no invitee argument
SELECT assert_ok('request_factory_declared_initial', (SELECT state='new' FROM membership_request WHERE id='00000000-0000-0000-0000-000000000070'));
UPDATE membership_request SET state='approving' WHERE id='00000000-0000-0000-0000-000000000070';
UPDATE membership_request SET state='approved' WHERE id='00000000-0000-0000-0000-000000000070';
DO $$ BEGIN
  UPDATE membership_request SET state='new' WHERE id='00000000-0000-0000-0000-000000000070';
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKT01' THEN RAISE NOTICE 'ok AKT01 (lifecycle)'; END $$;
INSERT INTO storage_bucket (entity_id, max_file_size) VALUES ('00000000-0000-0000-0000-000000000020', 1000000);
INSERT INTO blob (content_hash,name,size) VALUES ('\xdead',gen_random_uuid()::text,10);
INSERT INTO file (id, bucket_id, content_hash, mime, size, name, created_by,content_metadata) VALUES ('00000000-0000-0000-0000-000000000090','00000000-0000-0000-0000-000000000020','\xdead','image/png',10,'a.png','00000000-0000-0000-0000-000000000010',jsonb_build_object('format',lower('image/png'),'format_version',1));
INSERT INTO profile(entity_id,entity_type,display_name,description) VALUES
 ('00000000-0000-0000-0000-000000000040','post','Poll','no images');
-- no orphan files at the end of the scenario (the harness asserts this after EVERY test, so a missed ref fails immediately, not after the sweep)
SELECT assert_ok('orphan_files_after_scenario', (SELECT count(*) FROM file f WHERE f.owner_entity_id IS NULL
   AND NOT EXISTS (SELECT 1 FROM document d WHERE d.content_file_id = f.id OR d.preview_file_id = f.id)
   AND NOT EXISTS (SELECT 1 FROM link l WHERE l.file_id = f.id)
   AND NOT EXISTS (SELECT 1 FROM attestation a WHERE a.payload_file_id = f.id)) = 1);   -- the staging fixture above has no reference
INSERT INTO credential(actor_id,resource_id,role) VALUES('00000000-0000-0000-0000-000000000013','00000000-0000-0000-0000-000000000020','member');
UPDATE entity SET created_by='00000000-0000-0000-0000-000000000013' WHERE id='00000000-0000-0000-0000-000000000040';
-- helpers
SELECT assert_ok('nearest_space_ok', entity_space('00000000-0000-0000-0000-000000000041') = '00000000-0000-0000-0000-000000000020');
SELECT assert_ok('subtree_of_root', (SELECT count(*) FROM entity_subtree('00000000-0000-0000-0000-000000000020')) = 8);   -- spaces 20,21,22,25 + posts 40,41,45 + request 70 (a request's parent is its resource)
SELECT assert_ok('ancestor_chain_depths_ok', (
  SELECT array_agg(id::text||':'||depth ORDER BY depth) FROM entity_ancestors('00000000-0000-0000-0000-000000000021'))
  = ARRAY['00000000-0000-0000-0000-000000000021:0','00000000-0000-0000-0000-000000000020:1','00000000-0000-0000-0000-000000000001:2']);
-- The only self-parent is the platform, and it is unique.
DO $$ DECLARE x uuid := uuidv7(); BEGIN
  BEGIN
    INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES(x,'space',x,'00000000-0000-0000-0000-00000000000b');
    RAISE EXCEPTION 'non-platform self-parent accepted';
  EXCEPTION WHEN check_violation THEN NULL; END;
  BEGIN
    UPDATE entity SET parent_id=id WHERE id='00000000-0000-0000-0000-000000000041';
    RAISE EXCEPTION 'entity became its own parent';
  EXCEPTION WHEN check_violation THEN NULL; END;
  BEGIN
    INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES(x,'platform',x,'00000000-0000-0000-0000-00000000000b');
    RAISE EXCEPTION 'second platform accepted';
  EXCEPTION WHEN unique_violation THEN NULL; END;
  RAISE NOTICE 'ok tree_self_parent_admits_only_the_platform';
END $$;
-- Every ancestor walk terminates at parent_id = id, from the platform and from a deep entity (post 41).
SELECT assert_ok('tree_walks_stop_at_the_platform',
  (SELECT array_agg(id::text||':'||depth) FROM entity_ancestors(platform_id()))=ARRAY[platform_id()::text||':0']
  AND (SELECT array_agg(id ORDER BY depth) FROM entity_ancestors('00000000-0000-0000-0000-000000000041'))
    =ARRAY['00000000-0000-0000-0000-000000000041','00000000-0000-0000-0000-000000000040','00000000-0000-0000-0000-000000000020',platform_id()]
  AND (SELECT count(*)=count(DISTINCT id) AND count(*)=(SELECT count(*) FROM entity) AND bool_and(depth>0 OR id=platform_id())
    FROM entity_subtree(platform_id()))
  AND (SELECT array_agg(id ORDER BY depth) FROM entity_subtree('00000000-0000-0000-0000-000000000041'))=ARRAY['00000000-0000-0000-0000-000000000041']::uuid[]
  AND EXISTS (SELECT FROM public.authz_path_step
    WHERE relation='auth_source' AND variant=1 AND ordinal=1
      AND kind='parent' AND direction='forward' AND NOT repeat AND NOT include_origin)
  AND EXISTS (SELECT FROM public.authz_path_step
    WHERE relation='root' AND variant=1 AND ordinal=1
      AND kind='parent' AND direction='forward' AND repeat AND include_origin AND pick='nearest'
      AND candidate_type='space' AND parent_type='platform')
  AND EXISTS (SELECT FROM public.authz_path_step
    WHERE relation='platform_child' AND variant=1 AND ordinal=1
      AND kind='parent' AND direction='forward' AND repeat AND include_origin AND pick='nearest'
      AND candidate_type IS NULL AND parent_type='platform')
);
-- Every platform_child test lists each live platform child (all but the tombstones node and
-- a content tombstone), so a type newly placed under the platform keeps the grants these rules give its content.
SELECT assert_ok('platform_child_lists_every_live_platform_child', NOT EXISTS (
  SELECT FROM public.predicate p WHERE p.edge='platform_child' AND (p.fact<>'entity_type'
    OR (SELECT array_agg(DISTINCT (v).string_value ORDER BY (v).string_value) FROM unnest(p."values") v)
      IS DISTINCT FROM (SELECT array_agg(DISTINCT h.child_type::text ORDER BY h.child_type::text)
        FROM public.entity_type_allowed_hierarchy h
        WHERE h.parent_type='platform' AND h.child_type NOT IN ('tombstone','tombstones')))));
-- The post walk of post_subtree_check and the depth walk of trg_entity_validate stop at the platform
-- (the depth walk from a deep entity is the AKH04 space-depth refusal above).
DO $$ BEGIN
  PERFORM post_subtree_check(platform_id());
  PERFORM post_subtree_check('00000000-0000-0000-0000-000000000041');
  UPDATE entity SET parent_id=id WHERE id=platform_id();
  RAISE NOTICE 'ok tree_post_and_depth_walks_stop_at_the_platform';
END $$;
SELECT assert_ok('path_walk_prefix_and_missing_ok', (
  SELECT array_agg(id::text||':'||depth ORDER BY depth) FROM entity_by_path(ARRAY['my-space','challenges','sub','missing']))
  = ARRAY['00000000-0000-0000-0000-000000000020:1','00000000-0000-0000-0000-000000000021:3']
  AND (SELECT count(*)=1 AND bool_and(id IS NULL AND entity_type IS NULL AND handle IS NULL AND depth=1)
       FROM entity_by_path(ARRAY['missing']))
  AND NOT EXISTS(SELECT 1 FROM entity_by_path(ARRAY[]::text[])));
-- A discussion URL crosses its category without crossing into another content owner's posts.
SAVEPOINT forum_route_fixture;
DO $$ DECLARE forum_ uuid:='00000000-0000-0000-0000-000000000005';
 releases_ uuid:='00000000-0000-0000-0000-000000000030';
 help_ uuid:='00000000-0000-0000-0000-000000000033';
 actor_ uuid:='00000000-0000-0000-0000-000000000010'; discussion_ uuid; duplicate_ uuid;
BEGIN
  discussion_:=create_entity_with_profile('post',releases_,'discussion-route','Discussion route',p_created_by=>actor_);
  INSERT INTO post(id,content_kind) VALUES(discussion_,'text');
  UPDATE entity SET handle='space-only-route' WHERE id='00000000-0000-0000-0000-000000000040';
  PERFORM assert_ok('forum_routes_use_only_forum_containment',
    (SELECT id FROM entity_by_path(ARRAY['forum']) WHERE depth=1)=forum_
    AND (SELECT id FROM entity_by_path(ARRAY['forum','releases']) WHERE depth=2)=releases_
    AND (SELECT id FROM entity_by_path(ARRAY['forum','discussion','discussion-route']) WHERE depth=3)=discussion_
    AND NOT EXISTS (SELECT FROM entity_by_path(ARRAY['forum','discussion','space-only-route']) WHERE depth=3 AND id IS NOT NULL));
  duplicate_:=create_entity_with_profile('post',help_,'discussion-route','Duplicate route',p_created_by=>actor_);
  INSERT INTO post(id,content_kind) VALUES(duplicate_,'text');
  PERFORM assert_ok('forum_discussion_path_refuses_ambiguous_handles',
    NOT EXISTS (SELECT FROM entity_by_path(ARRAY['forum','discussion','discussion-route']) WHERE depth=3 AND id IS NOT NULL));
END $$;
ROLLBACK TO SAVEPOINT forum_route_fixture;
RELEASE SAVEPOINT forum_route_fixture;
SELECT assert_ok('blueprint_clone_internal_and_opt_in_ok',
  blueprint_clone('{"clone":true}') AND NOT blueprint_clone('{"clone":true,"internal":true}')
  AND NOT blueprint_clone('{"clone":false}') AND NOT blueprint_clone('{}') AND NOT blueprint_clone(NULL));
-- =====================================================================
-- files, reparent, cleanup, erasure, overlay precedence, drafts/responses, scoped platform roles,
-- audience inheritance, suspended actors, VC deletion, cumulative membership, delegation, registry-driven lifecycles
-- =====================================================================

INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000014','user','00000000-0000-0000-0000-000000000001','dave','00000000-0000-0000-0000-000000000014');
INSERT INTO "user"(id,email) VALUES ('00000000-0000-0000-0000-000000000014','d@x');
INSERT INTO credential (actor_id, resource_id, role) VALUES ('00000000-0000-0000-0000-000000000010','00000000-0000-0000-0000-000000000020','admin');
-- AKF01 bucket rule: an owner's file lives in the owner's bucket; its writers check it
SELECT assert_ok('entity_bucket_ok', entity_bucket('00000000-0000-0000-0000-000000000041') = '00000000-0000-0000-0000-000000000020');
-- Renaming releases the old spelling; no legacy URL history is stored.
UPDATE entity SET handle='renamed' WHERE id='00000000-0000-0000-0000-000000000025';
-- Raw historical inserts require declared state; product creation selects the initial state.
DO $$ BEGIN
  -- the request's tree parent is its resource
  INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES('00000000-0000-0000-0000-000000000072','membership_request','00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-000000000014');
  INSERT INTO membership_request(id,kind,actor_id,state,machine,roles) VALUES('00000000-0000-0000-0000-000000000072','membership_application','00000000-0000-0000-0000-000000000014','undeclared-state','membership_request:application','{}'::public.authz_credential_role[]);
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok lifecycle_fk_refuses_undeclared_imported_state'; END $$;
SAVEPOINT partition_fixture;
INSERT INTO notification (id, recipient_id, outbox_id, type_id, created_at) VALUES ('00000000-0000-0000-0000-0000000000a1','00000000-0000-0000-0000-000000000010',1,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name='mention'),now());
DO $$ BEGIN
  INSERT INTO notification (id,recipient_id,outbox_id,type_id) SELECT uuidv7(),'00000000-0000-0000-0000-000000000010',2,id FROM attribute_type WHERE kind='message' LIMIT 1;
  RAISE EXCEPTION 'notification accepted a foreign registry kind';
EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok notification_registry_kind_fk'; END $$;
INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,payload) VALUES ('partition-probe','00000000-0000-0000-0000-000000000010','00000000-0000-0000-0000-000000000040','00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-000000000020','{"partition_probe":true}');
-- notification.activity_row_id is a logical reference, not an FK: moving activity must preserve identity.
CREATE TEMP TABLE partition_activity_original AS SELECT row_id FROM activity WHERE payload @> '{"partition_probe":true}';
SELECT assert_ok('activity_partitions_created_ok', ensure_partitions('activity',1)=2);
SELECT assert_ok('notification_partitions_created_ok', ensure_partitions('notification',1)=2);
ROLLBACK TO SAVEPOINT partition_fixture;
RELEASE SAVEPOINT partition_fixture;
-- Organization ownership fixture for subsequent physical checks.
INSERT INTO entity (id, entity_type, parent_id, handle, created_by) VALUES ('00000000-0000-0000-0000-000000000015','organization','00000000-0000-0000-0000-000000000001','acme','00000000-0000-0000-0000-000000000010');
INSERT INTO organization (id) VALUES ('00000000-0000-0000-0000-000000000015');
INSERT INTO credential(actor_id,resource_id,role) VALUES('00000000-0000-0000-0000-000000000014','00000000-0000-0000-0000-000000000015','associate'),('00000000-0000-0000-0000-000000000015','00000000-0000-0000-0000-000000000020','member'),('00000000-0000-0000-0000-000000000010','00000000-0000-0000-0000-000000000015','owner');
INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES('00000000-0000-0000-0000-000000000201','account','00000000-0000-0000-0000-000000000015','00000000-0000-0000-0000-000000000010');
INSERT INTO account(id) VALUES('00000000-0000-0000-0000-000000000201');
SELECT assign_account_base_plans('00000000-0000-0000-0000-000000000201');
INSERT INTO credential(actor_id,resource_id,role) VALUES('00000000-0000-0000-0000-000000000015','00000000-0000-0000-0000-000000000201','owner');
-- Retained physical fixture for the later root-deletion invariant.
SELECT create_entity_with_profile('document','00000000-0000-0000-0000-000000000040',
  'guard-document-061','Guard document',p_doc_type=>'excalidraw',
  p_id=>'00000000-0000-0000-0000-000000000061',p_created_by=>'00000000-0000-0000-0000-00000000000b');
-- update_policy is the content_update fact; the factory wrote its type default contributors.
INSERT INTO document (id, doc_type)
VALUES ('00000000-0000-0000-0000-000000000061','excalidraw');
-- Historical INSERT and prospective admission are distinct; reparent keeps its physical parent check.
-- No audience credentials remain (the anonymous actor ...0008 holds none; audiences come from the
-- actor's type). The parent-type declaration is checked on the role rows that carry one (room members only under
-- messaging; space members per parent type, db/seed/types/credential_allowed_role.tsv), and a root converted to a subspace
-- re-checks its holders (a subspace member needs the parent's member role).
DO $$
DECLARE root uuid := '00000000-0000-0000-0000-000000000020';
  dave uuid := '00000000-0000-0000-0000-000000000014';
  moving uuid; group_ uuid; parent_types_ public.authz_entity_type[];
BEGIN
  IF EXISTS(SELECT FROM credential WHERE actor_id='00000000-0000-0000-0000-000000000008')
     OR (SELECT entity_type FROM entity WHERE id='00000000-0000-0000-0000-000000000008') IS DISTINCT FROM 'anonymous' THEN
    RAISE EXCEPTION 'the anonymous actor is not a credential-free anonymous entity'; END IF;
  INSERT INTO entity(entity_type,parent_id,created_by) VALUES('room','00000000-0000-0000-0000-000000000002','00000000-0000-0000-0000-000000000010')
    RETURNING id INTO group_;
  INSERT INTO room(id,kind) VALUES(group_,'group');
  SELECT (rule.policy).parent_types INTO parent_types_ FROM public.authz_credential_role_selection(ARRAY(
    SELECT ROW(group_,'member',ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
    FROM entity a WHERE a.id='00000000-0000-0000-0000-000000000010'),false) rule;
  IF parent_types_ IS DISTINCT FROM ARRAY['messaging']::public.authz_entity_type[] THEN
    RAISE EXCEPTION 'room member parent-type declaration is missing';
  END IF;
  RAISE NOTICE 'ok audience_parent_type_declaration';
  -- audiences are rows per actor type (db/seed/types/entity_type_config.tsv authz_audiences)
  IF (SELECT jsonb_object_agg(entity_type,to_jsonb(authz_audiences)) FROM entity_type_config WHERE authz_audiences IS NOT NULL)
     IS DISTINCT FROM '{"user":["anonymous","registered"],"organization":["anonymous","registered"],"guest":["anonymous"],
       "parked_actor":[],"anonymous":["anonymous"],"space":["anonymous","registered"],"membership_request":[],"account":["anonymous","registered"],
       "virtual_contributor":["anonymous","registered"]}'::jsonb THEN
    RAISE EXCEPTION 'audience rows per actor kind differ'; END IF;
  RAISE NOTICE 'ok audience_rows_per_actor_kind';

  moving:=create_space_graph(platform_id(),NULL,'Moving public root',
    '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"inherit","visibility":"active"}',
    '00000000-0000-0000-0000-000000000011',platform_id()); -- required creator (the platform: no creator roles)
  INSERT INTO credential(actor_id,resource_id,role) VALUES(dave,moving,'member');
  BEGIN
    UPDATE entity SET parent_id=root WHERE id=moving;
    UPDATE space SET account_id=NULL WHERE id=moving;
    SET CONSTRAINTS entity_reparent IMMEDIATE;
    RAISE EXCEPTION 'root member survived conversion to a subspace without the parent role';
  EXCEPTION WHEN SQLSTATE 'AKR04' THEN NULL; END;
  UPDATE entity SET parent_id=root WHERE id=moving;
  UPDATE space SET account_id=NULL WHERE id=moving;
  DELETE FROM credential WHERE resource_id=moving AND actor_id=dave;
  SET CONSTRAINTS entity_reparent IMMEDIATE;
  RAISE NOTICE 'ok audience_root_conversion_requires_revoke';
  SET CONSTRAINTS entity_reparent DEFERRED;
  UPDATE space SET account_id='00000000-0000-0000-0000-000000000011' WHERE id=moving;
  UPDATE entity SET parent_id=platform_id() WHERE id=moving;
  INSERT INTO credential(actor_id,resource_id,role) VALUES(dave,moving,'member');
  SET CONSTRAINTS entity_reparent IMMEDIATE;
  IF NOT EXISTS(SELECT FROM credential WHERE actor_id=dave AND resource_id=moving
      AND role::public.authz_relation='member'::public.authz_relation) THEN
    RAISE EXCEPTION 'promoted root did not retain its member credential';
  END IF;
  RAISE NOTICE 'ok audience_promotion_keeps_member';
  RAISE EXCEPTION 'rollback admission fixtures' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL;
END $$;
-- Exercise the previously unasserted fail-closed branches with actual invalid writes.
DO $$ BEGIN
  INSERT INTO entity(entity_type,parent_id,created_by) VALUES('unknown-fixture-type',platform_id(),'00000000-0000-0000-0000-00000000000b'); -- required creator
  RAISE EXCEPTION 'unknown entity type accepted';
EXCEPTION WHEN invalid_text_representation THEN RAISE NOTICE 'ok unknown_entity_type_enum_decode_refused'; END $$;
-- The label set equals the seed vocabulary and every label is a declared type (legacy_object is gone).
-- No parentless entity (requires_parent and AKH01 are gone; the hierarchy trigger refuses first).
DO $$ BEGIN
  INSERT INTO entity(entity_type,created_by) VALUES('space','00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'parentless space accepted';
EXCEPTION WHEN SQLSTATE 'AKH02' OR not_null_violation THEN RAISE NOTICE 'ok parentless_entity_refused'; END $$;
DO $$ BEGIN
  INSERT INTO label(entity_id,value_id,actor_id) VALUES('00000000-0000-0000-0000-000000000040',
    '00000000-0000-0000-0000-000000000031','00000000-0000-0000-0000-000000000010');
  RAISE EXCEPTION 'non-actor label accepted actor';
EXCEPTION WHEN SQLSTATE 'AKC02' THEN RAISE NOTICE 'ok AKC02'; END $$;

DO $$ DECLARE p uuid; child uuid; BEGIN
  INSERT INTO entity(entity_type,parent_id,created_by) VALUES('post','00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-00000000000b') RETURNING id INTO p; -- required creator
  INSERT INTO post(id,content_kind) VALUES(p,'text');
  INSERT INTO entity(entity_type,parent_id,created_by) VALUES('post',p,'00000000-0000-0000-0000-00000000000b') RETURNING id INTO child; -- required creator
  INSERT INTO post(id,content_kind) VALUES(child,'text');
  RAISE EXCEPTION 'response accepted by a post without responses';
EXCEPTION WHEN SQLSTATE 'AKP01' THEN RAISE NOTICE 'ok AKP01'; END $$;
DO $$ BEGIN
  DELETE FROM choice WHERE id='00000000-0000-0000-0000-000000000032';
  DELETE FROM choice WHERE id='00000000-0000-0000-0000-000000000031';
  RAISE EXCEPTION 'last used stage deleted';
EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok used_last_stage_referenced'; END $$;
-- VC and knowledge-base fixtures for the hierarchy guards.
INSERT INTO entity (id, entity_type, parent_id, handle,created_by) VALUES ('00000000-0000-0000-0000-000000000100','virtual_contributor','00000000-0000-0000-0000-000000000011','vc-one','00000000-0000-0000-0000-00000000000b'); -- required creator
INSERT INTO agent (id,entity_type, kind, status) VALUES ('00000000-0000-0000-0000-000000000100','virtual_contributor','vc','ready'); -- the engine lives on ai_persona
-- The knowledge base is its own entity type (no space row, no handle)
INSERT INTO entity (id, entity_type, parent_id, created_by) VALUES ('00000000-0000-0000-0000-000000000101','knowledge_base','00000000-0000-0000-0000-000000000100','00000000-0000-0000-0000-00000000000b');
UPDATE agent SET knowledge_kind='space', knowledge_entity_id='00000000-0000-0000-0000-000000000101' WHERE id='00000000-0000-0000-0000-000000000100';
INSERT INTO entity (id, entity_type, parent_id,created_by) VALUES ('00000000-0000-0000-0000-000000000102','room','00000000-0000-0000-0000-000000000021','00000000-0000-0000-0000-00000000000b'); -- required creator
INSERT INTO room (id, kind) VALUES ('00000000-0000-0000-0000-000000000102','comments');
-- Defaults and required About are declarations, not activation.
-- CUMULATIVE MEMBERSHIP (deferred): member of a subspace ⇒ member of its parent; a move that breaks it fails
DO $$ BEGIN
  INSERT INTO credential (actor_id, resource_id, role) VALUES ('00000000-0000-0000-0000-000000000014','00000000-0000-0000-0000-000000000021','member');
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKR04' THEN RAISE NOTICE 'ok AKR04 (cumulative membership on grant)'; END $$;
INSERT INTO credential (actor_id, resource_id, role) VALUES ('00000000-0000-0000-0000-000000000014','00000000-0000-0000-0000-000000000020','member'),
  ('00000000-0000-0000-0000-000000000014','00000000-0000-0000-0000-000000000021','member'), ('00000000-0000-0000-0000-000000000014','00000000-0000-0000-0000-000000000025','member');
DO $$ BEGIN
  -- Keep the destination at L1 so this checks membership rather than depth.
  UPDATE entity SET parent_id='00000000-0000-0000-0000-000000000020' WHERE id='00000000-0000-0000-0000-000000000022';
  UPDATE entity SET parent_id='00000000-0000-0000-0000-000000000022' WHERE id='00000000-0000-0000-0000-000000000025';
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKR04' THEN RAISE NOTICE 'ok AKR04 (cumulative membership on move)'; END $$;
-- REPARENT re-checks the subtree: a post moved into a space with a foreign stage; a post with responses demoted under another post
DO $$ BEGIN
  UPDATE entity SET parent_id='00000000-0000-0000-0000-000000000021' WHERE id='00000000-0000-0000-0000-000000000040';
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKV02' THEN RAISE NOTICE 'ok AKV02 (reparent with foreign stage)'; END $$;
INSERT INTO entity (id, entity_type, parent_id,created_by) VALUES ('00000000-0000-0000-0000-000000000048','post','00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-00000000000b'),('00000000-0000-0000-0000-000000000050','post','00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-00000000000b'); -- required creator
INSERT INTO post (id, content_kind, response_kind) VALUES ('00000000-0000-0000-0000-000000000048','text','text'),('00000000-0000-0000-0000-000000000050','text','text');
INSERT INTO entity (id, entity_type, parent_id,created_by) VALUES ('00000000-0000-0000-0000-000000000049','post','00000000-0000-0000-0000-000000000048','00000000-0000-0000-0000-00000000000b'); -- required creator
INSERT INTO post (id, content_kind) VALUES ('00000000-0000-0000-0000-000000000049','text');
DO $$ BEGIN
  UPDATE entity SET parent_id='00000000-0000-0000-0000-000000000050' WHERE id='00000000-0000-0000-0000-000000000048';
  SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
  RAISE EXCEPTION 'guard failed';
EXCEPTION WHEN SQLSTATE 'AKH04' THEN RAISE NOTICE 'ok AKH04 (demote post with responses)'; END $$;
-- Frozen-payload integrity covers explicit fact removal, delayed copies and recipients; not arbitrary prose.
SAVEPOINT frozen_actor_fact_fixture;
DO $$ DECLARE u uuid; other_actor uuid := '00000000-0000-0000-0000-000000000014'; p jsonb; v_id bigint; v_kind text; v_bad jsonb;
BEGIN
  u:=create_entity_with_profile('user',platform_id(),'typed-erin','Erin Typed',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
  INSERT INTO "user"(id,email) VALUES(u,'typed-erin@x');
  p := jsonb_build_object('refs',jsonb_build_object('actors',jsonb_build_array(u::text,other_actor::text)),
    'actor_facts',jsonb_build_object(u::text,jsonb_build_object('display_name','Erin Typed','email','typed-erin@x'),
                                  other_actor::text,jsonb_build_object('display_name','Alice')),
    'title','Erin Typed is also a literal title','command_target',u::text);
  SELECT name INTO v_kind FROM attribute_type WHERE kind='notification' ORDER BY id LIMIT 1;
  INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('test.fact.v1',u,p) RETURNING id INTO v_id;
  INSERT INTO outbox(kind,aggregate_id,payload,published_at) VALUES ('test.fact.v1',u,p,now());
  INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,payload) VALUES ('test.fact',u,u,'00000000-0000-0000-0000-000000000020','00000000-0000-0000-0000-000000000020',p);
  INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload)
    VALUES (uuidv7(),other_actor,v_id,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name=v_kind),p);
  -- Physical fixture only: declare the parked identity, then exercise permitted fact removal.
  INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
    VALUES(u,'user','scrub',statement_timestamp(),bound_actor(),'{}');
  UPDATE entity SET entity_type='parked_actor',handle='erased-'||id::text WHERE id=u;
  DELETE FROM "user" WHERE id=u;
  UPDATE outbox SET payload=payload #- ARRAY['actor_facts',u::text] WHERE aggregate_id=u;
  UPDATE activity SET payload=payload #- ARRAY['actor_facts',u::text] WHERE actor_id=u;
  UPDATE notification SET payload=payload #- ARRAY['actor_facts',u::text] WHERE outbox_id=v_id;
  IF EXISTS (SELECT 1 FROM outbox WHERE aggregate_id=u AND payload->'actor_facts' ? u::text)
     OR EXISTS (SELECT 1 FROM activity WHERE payload->'actor_facts' ? u::text)
     OR EXISTS (SELECT 1 FROM notification WHERE recipient_id=u OR payload->'actor_facts' ? u::text) THEN
    RAISE EXCEPTION 'typed facts survive source/destination erasure';
  END IF;
  RAISE NOTICE 'ok typed_frozen_facts_explicit_actor_removal';
  IF (SELECT count(*) FROM outbox WHERE aggregate_id=u AND payload->'actor_facts'->other_actor::text->>'display_name'='Alice'
      AND payload->>'title'='Erin Typed is also a literal title' AND payload->>'command_target'=u::text
      AND payload #> '{refs,actors}' @> jsonb_build_array(u::text)) <> 2 THEN
    RAISE EXCEPTION 'erasure destroyed unrelated facts or typed references';
  END IF;
  RAISE NOTICE 'ok typed_erasure_preserves_other_facts';
  BEGIN
    INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('test.fact.v1',u,p);
    RAISE EXCEPTION 'stale source insert accepted';
  EXCEPTION WHEN SQLSTATE 'AKE02' THEN RAISE NOTICE 'ok typed_erasure_late_producer_denied'; END;
  BEGIN
    INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload) VALUES (uuidv7(),other_actor,v_id+100000,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name=v_kind),p);
    RAISE EXCEPTION 'stale broker copy accepted';
  EXCEPTION WHEN SQLSTATE 'AKE02' THEN RAISE NOTICE 'ok typed_erasure_late_materialization_denied'; END;
  INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload)
    VALUES (uuidv7(),other_actor,v_id+100001,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name=v_kind),redact_actor_facts(p));
  IF EXISTS (SELECT 1 FROM notification WHERE payload->'actor_facts' ? u::text) THEN
    RAISE EXCEPTION 'sanitized delayed delivery restored facts';
  END IF;
  RAISE NOTICE 'ok typed_erasure_late_materialization_redacted';
  BEGIN
    INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload) VALUES (uuidv7(),u,v_id+100002,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name=v_kind),'{}');
    RAISE EXCEPTION 'erased recipient accepted';
  EXCEPTION WHEN SQLSTATE 'AKE02' THEN RAISE NOTICE 'ok typed_erasure_recipient_denied'; END;
  BEGIN
    UPDATE outbox SET payload=p WHERE id=v_id;
    RAISE EXCEPTION 'frozen facts restored by UPDATE';
  EXCEPTION WHEN SQLSTATE 'AKE03' THEN RAISE NOTICE 'ok typed_erasure_update_restore_denied'; END;
  UPDATE outbox SET published_at=NULL,redelivery=redelivery+1 WHERE id=v_id;
  IF (SELECT redelivery FROM outbox WHERE id=v_id) <> 1 THEN RAISE EXCEPTION 'transport metadata update blocked'; END IF;
  RAISE NOTICE 'ok typed_erasure_replay_metadata_allowed';
  BEGIN
    UPDATE notification SET recipient_id=u WHERE recipient_id=other_actor AND outbox_id=v_id;
    RAISE EXCEPTION 'notification retargeted to erased recipient';
  EXCEPTION WHEN SQLSTATE 'AKE03' THEN RAISE NOTICE 'ok typed_erasure_recipient_retarget_denied'; END;
  -- no user suspension state, so typed_erasure_suspension_retains_facts left.
  FOR v_bad IN SELECT value FROM jsonb_array_elements(jsonb_build_array(
      '{"refs":{"actors":"not-array"}}'::jsonb, '{"refs":{"actors":[null]}}'::jsonb,
      '{"refs":{"actors":["bad-uuid"]}}'::jsonb, '{"refs":{"subjects":[10]}}'::jsonb,
      '{"actor_facts":null}'::jsonb, jsonb_build_object('actor_facts',jsonb_build_object(u::text,'{}'::jsonb)))) LOOP
    BEGIN
      INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('test.fact.v1',u,v_bad);
      RAISE EXCEPTION 'invalid typed payload accepted';
    EXCEPTION WHEN SQLSTATE 'AKE01' THEN NULL; END;
  END LOOP;
  RAISE NOTICE 'ok typed_erasure_malformed_refs_denied';
END $$;
SET CONSTRAINTS parked_actor_shape,entity_parking_shape,user_parking_shape IMMEDIATE;
ROLLBACK TO SAVEPOINT frozen_actor_fact_fixture;
RELEASE SAVEPOINT frozen_actor_fact_fixture;
SET CONSTRAINTS parked_actor_shape,entity_parking_shape,user_parking_shape DEFERRED;
-- User construction keeps audience membership at the platform, not per profile.
DO $$ DECLARE u uuid; BEGIN
  u := (create_user_graph('frank', 'frank@x', 'Frank', 'F', 'Frank F')->>'user_id')::uuid;
  -- the anonymous actor ...0008 holds no credential; ...0009 is gone
  IF EXISTS (SELECT 1 FROM credential WHERE resource_id=u AND actor_id='00000000-0000-0000-0000-000000000008') THEN
    RAISE EXCEPTION 'per-actor audience credential minted';
  END IF;
  RAISE NOTICE 'ok profile_creation_has_no_per_actor_audience_credentials';
END $$;
-- listed and discovery_scope are pack/hub fields written under UPDATE (db/seed/types/entity_type_config.tsv:22-23).
DO $$ DECLARE org_space uuid; org_subspace uuid;
BEGIN
  org_space:=create_space_graph(platform_id(),NULL,'A7 org collaboration',
    '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}', -- switches and parent rights policy are space facts
    '00000000-0000-0000-0000-000000000201',platform_id()); -- required creator (the platform: no creator roles)
  org_subspace:=create_space_graph(org_space,NULL,'Ordinary collaboration subspace',
    '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
  IF NOT EXISTS(SELECT FROM entity e JOIN space s ON s.id=e.id
      WHERE e.id=org_subspace AND e.parent_id=org_space AND s.account_id IS NULL) THEN -- no space kind
    RAISE EXCEPTION 'subspace host shape differs';
  END IF;
  RAISE NOTICE 'ok ordinary_subspace_has_no_host_account';
  RAISE EXCEPTION 'rollback subspace fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- Organisation verification is the legacy machine; requesting and rejecting are REQUEST_ORGANIZATION_VERIFICATION,
-- the rest VERIFY_ORGANIZATION (db/seed/attributes/lifecycle_transition.tsv).
-- No suspension: the organisation and user status machines hold only active.
DO $$ BEGIN
  INSERT INTO credential (actor_id, resource_id, role)
  VALUES ('00000000-0000-0000-0000-000000000010',platform_id(),'community-reader');
  RAISE EXCEPTION 'removed role accepted';
EXCEPTION WHEN SQLSTATE '22P02' THEN RAISE NOTICE 'ok removed community-reader rejected'; END $$;
SELECT assert_ok('vc_knowledge_reference_preserved', EXISTS (SELECT 1 FROM entity WHERE id='00000000-0000-0000-0000-000000000101' AND entity_type='knowledge_base'));
SELECT assert_ok('root_space_document_preserved', EXISTS(SELECT 1 FROM document
  WHERE id='00000000-0000-0000-0000-000000000061' AND content_file_id IS NULL));
-- Replay changes transport generation, never the immutable business id; overflow must not wrap.
DO $$ DECLARE oid bigint; generation smallint;
BEGIN
  INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('test.replay.v1','00000000-0000-0000-0000-000000000001','{}') RETURNING id, redelivery INTO oid, generation;
  IF generation <> 0 THEN RAISE EXCEPTION 'guard failed: initial redelivery'; END IF;
  RAISE NOTICE 'ok outbox redelivery starts zero';
  BEGIN
    UPDATE outbox SET redelivery=-1 WHERE id=oid;
    RAISE EXCEPTION 'guard failed';
  EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok outbox negative redelivery rejected'; END;
  UPDATE outbox SET redelivery=32767 WHERE id=oid;
  BEGIN
    UPDATE outbox SET redelivery=redelivery+1 WHERE id=oid;
    RAISE EXCEPTION 'guard failed';
  EXCEPTION WHEN numeric_value_out_of_range THEN RAISE NOTICE 'ok outbox redelivery overflow rejected'; END;
END $$;
DO $$ BEGIN
  BEGIN
    INSERT INTO room(id,kind) VALUES(platform_id(),'comments');
    SET CONSTRAINTS room_id_entity_type_fkey IMMEDIATE;
    RAISE EXCEPTION 'room specialization belongs to another entity type';
  EXCEPTION WHEN foreign_key_violation THEN
    RAISE NOTICE 'ok specialization_foreign_key_requires_matching_type';
  END;
END $$;
-- Structural blueprint content, asset rebucketing, placement and authorization boundaries.
-- Independent file fixture runs in its own actor transaction below.



SAVEPOINT single_carrier_fixture;
-- The space column is the sole settings carrier, independent of read authority.
DO $$ DECLARE g jsonb; source_space uuid; settings_type uuid;
BEGIN
  g:=create_user_graph('bp-placement-source','bp-placement-source@x','Source','User','Source User');
  -- no homepage space kind; the settings carrier is checked on an ordinary space
  source_space:=create_space_graph(platform_id(),'bp-placement','Placement',
    '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',
    (g->>'account_id')::uuid,(g->>'user_id')::uuid);
  SELECT id INTO STRICT settings_type FROM attribute_type WHERE namespace='core' AND name='space_settings';
  BEGIN
    INSERT INTO entity_attribute(entity_id,attribute_type_id,value) VALUES(source_space,settings_type,'{}');
    RAISE EXCEPTION 'duplicate space settings carrier accepted';
  EXCEPTION WHEN SQLSTATE 'AKS04' THEN RAISE NOTICE 'ok space_settings_single_carrier'; END;
END $$;

ROLLBACK TO single_carrier_fixture;
RELEASE single_carrier_fixture;

-- This gate checks declared ID-named paths, not payload contents or a proof of reference freedom.
-- Guidelines has a NULL section schema. Purpose and choice value-settings shapes are explicit.
-- Open space_settings.form/limits and typed label maps retain their content; handlers validate
-- their semantics. Their full declarations require evidence, not invented schemas or stripping.
CREATE TEMP VIEW blueprint_unclassified_reference_paths AS
WITH RECURSIVE shapes AS (
  SELECT id,namespace||'.'||name AS name,value_schema AS shape,ARRAY[]::text[] AS path,options
  FROM attribute_type WHERE options->>'clone'='true' AND COALESCE(options->>'internal','false')<>'true'
  UNION ALL
  SELECT s.id,s.name,c.shape,s.path||c.key,s.options
  FROM shapes s CROSS JOIN LATERAL (
    SELECT key,value AS shape FROM jsonb_each(COALESCE(s.shape->'properties','{}'::jsonb))
    UNION ALL SELECT '*',s.shape->'items' WHERE jsonb_typeof(s.shape->'items')='object'
    UNION ALL SELECT '*',s.shape->'additionalProperties' WHERE jsonb_typeof(s.shape->'additionalProperties')='object'
  ) c
)
SELECT name,array_to_string(path,'.') AS path FROM shapes
WHERE path[cardinality(path)] ~ '_ids?$'
  AND NOT EXISTS (SELECT 1 FROM blueprint_reference_paths(options->'reference_paths') r WHERE r.keys=path AND r.kind='id');
-- Unsupported kinds/overlapping paths fail in the parser even when no payload uses them.
SELECT count(*) FROM attribute_type t CROSS JOIN LATERAL blueprint_reference_paths(t.options->'reference_paths');
SELECT assert_ok('blueprint_declared_reference_paths_classified',
  NOT EXISTS (SELECT 1 FROM blueprint_unclassified_reference_paths));
DO $$ DECLARE type_id uuid; original jsonb;
BEGIN
  SELECT id,value_schema INTO STRICT type_id,original FROM attribute_type WHERE namespace='core' AND name='space_settings';
  UPDATE attribute_type SET value_schema=jsonb_set(original,'{properties,unclassified_id}','{"type":"string"}') WHERE id=type_id;
  IF NOT EXISTS (SELECT 1 FROM blueprint_unclassified_reference_paths WHERE name='core.space_settings' AND path='unclassified_id') THEN
    RAISE EXCEPTION 'new undeclared reference path escaped registry gate';
  END IF;
  UPDATE attribute_type SET value_schema=original WHERE id=type_id;
  RAISE NOTICE 'ok blueprint_reference_path_gate_detects_new_field';
END $$;
-- A column representation uses the same declaration. Open leaves are the named limit above.
WITH RECURSIVE actual AS (
  SELECT s.id,s.settings AS value,t.value_schema AS shape,true AS declared
  FROM space s CROSS JOIN attribute_type t WHERE t.namespace='core' AND t.name='space_settings'
  UNION ALL
  SELECT a.id,e.value,COALESCE(a.shape->'properties'->e.key,a.shape->'additionalProperties'),
    a.shape->'properties' ? e.key OR jsonb_typeof(a.shape->'additionalProperties')='object'
  FROM actual a CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(a.value)='object' THEN a.value ELSE '{}'::jsonb END) e
  WHERE a.shape ? 'properties'
)
SELECT assert_ok('blueprint_space_settings_column_declared',NOT EXISTS(SELECT 1 FROM actual WHERE declared IS NOT TRUE));

SAVEPOINT share_factory_fixture;
-- Public SQL factories preserve identity and session binding.
DO $$ DECLARE gone uuid;
  deadline timestamptz:=now()+interval '1 day';
  owner_ uuid; space_ uuid; target_ uuid; graph jsonb;
BEGIN
  graph:=create_user_graph('coverage-host','coverage-host@x','Coverage','Host','Coverage Host');
  owner_:=(graph->>'user_id')::uuid;
  space_:=create_space_graph(platform_id(),'coverage-space','Coverage',
    '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}', -- switches and parent rights policy are space facts
    (graph->>'account_id')::uuid,owner_); -- switches and parent rights policy are space facts
  target_:=create_entity_with_profile('post',space_,NULL,'Shared',NULL,NULL,owner_);
  INSERT INTO post(id,content_kind) VALUES(target_,'text');
  gone:=create_guest_graph('Disposable','coverage-gone',deadline);
  IF NOT EXISTS(SELECT 1 FROM guest g JOIN entity e ON e.id=g.id WHERE g.id=gone
       AND g.display_name='Disposable' AND g.session_ref='coverage-gone' AND g.expires_at=deadline
       AND e.entity_type='guest' AND e.parent_id=platform_id()) THEN
    RAISE EXCEPTION 'guest factory lost identity or session binding';
  END IF;
  -- share_link and its factory are gone (a link is a membership_offer).
  RAISE NOTICE 'ok guest_factory_identity_and_session_binding';
END $$;

ROLLBACK TO share_factory_fixture;
RELEASE share_factory_fixture;



DO $$
DECLARE subject_ uuid; n integer; previous_ integer:=0; before_ bigint;
BEGIN
  SELECT e.id INTO STRICT subject_ FROM public.entity e
  WHERE e.id=public.bound_actor() AND public.actor_active(e.id);
  FOREACH n IN ARRAY ARRAY[50,500] LOOP
    INSERT INTO public.lifecycle_state(kind,state,initial,principal)
    SELECT 'attestation','guard_registry_growth_'||i,false,i%2=0 FROM generate_series(previous_+1,n) i;
    ANALYZE public.lifecycle_state;
    SELECT seq_tup_read INTO before_ FROM pg_catalog.pg_stat_xact_user_tables
      WHERE relid='public.lifecycle_state'::regclass;
    IF NOT public.actor_active(subject_) OR public.actor_active(uuidv7()) THEN
      RAISE EXCEPTION 'unrelated lifecycle rows changed the keyed liveness result';
    END IF;
    IF (SELECT seq_tup_read FROM pg_catalog.pg_stat_xact_user_tables
      WHERE relid='public.lifecycle_state'::regclass)>before_ THEN
      RAISE EXCEPTION 'keyed liveness scanned the lifecycle registry at % rows',n;
    END IF;
    previous_:=n;
  END LOOP;
  DELETE FROM public.lifecycle_state WHERE kind='attestation' AND starts_with(state,'guard_registry_growth_');
  ANALYZE public.lifecycle_state;
  RAISE NOTICE 'ok liveness_registry_growth_plan';
END $$;


-- Independent file fixture runs in its own actor transaction below.


-- A declared URI setting gets retention, manifest capture and bucket rebinding, without scanning siblings.
-- Independent file fixture runs in its own actor transaction below.

DO $$ DECLARE paths jsonb;
BEGIN
  FOREACH paths IN ARRAY ARRAY['["hub.space_ids"]'::jsonb,'[{"path":"x","kind":"unsupported"}]'::jsonb,
    '[{"path":"x","kind":"id"},{"path":"x.y","kind":"uri"}]'::jsonb] LOOP
    BEGIN
      PERFORM blueprint_portable_value('{}',paths);
      RAISE EXCEPTION 'unsupported reference declaration accepted';
    EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
  END LOOP;
  RAISE NOTICE 'ok reference_declaration_shape_kind_overlap_fail_closed';
END $$;

-- Evaluate every declared resource scope and actor type, including wildcard matches.
-- Row-local CHECK cannot see an empty overlay inheriting a blocked marker from its base.
CREATE FUNCTION pg_temp.privacy_declarations_allow_revocation() RETURNS boolean LANGUAGE sql AS $$
  WITH contexts AS (
    SELECT DISTINCT r.resource_type,r.role::public.authz_relation AS role,r.resource_id,t.entity_type AS actor_type
    FROM credential_allowed_role r CROSS JOIN entity_type_config t)
  SELECT NOT EXISTS(SELECT 1 FROM contexts x
    CROSS JOIN LATERAL (
      SELECT r.min_holders FROM credential_allowed_role r
      WHERE r.resource_type=x.resource_type AND r.role::public.authz_relation=x.role AND r.actor_type IN(ROW('exact',x.actor_type)::public.authz_actor_selector,ROW('any',NULL)::public.authz_actor_selector)
        AND (r.resource_id IS NULL OR r.resource_id=x.resource_id)
      ORDER BY (r.resource_id IS NOT NULL) DESC,((r.actor_type).mode='exact') DESC LIMIT 1) winner
    WHERE winner.min_holders IS NOT NULL AND EXISTS (
      SELECT 1 FROM credential_allowed_role r WHERE r.resource_type=x.resource_type AND r.role::public.authz_relation=x.role
        AND r.actor_type IN(ROW('exact',x.actor_type)::public.authz_actor_selector,ROW('any',NULL)::public.authz_actor_selector) AND (r.resource_id IS NULL OR r.resource_id=x.resource_id)
        AND cardinality(r.blocked_settings)>0));
$$;
SELECT assert_ok('credential_effective_privacy_floor_no_minimum',pg_temp.privacy_declarations_allow_revocation());

-- Draft marking revokes stored blocked grants and preserves explicit unblocked grants.
DO $$ DECLARE g jsonb; owner_ uuid; actor_ uuid; doc_ uuid; space_ uuid; link_ uuid;
  r record; cid uuid; member_ uuid;
BEGIN
  g:=create_user_graph('mint-owner','mint-owner@x','Mint','Owner','Mint Owner'); owner_:=(g->>'user_id')::uuid;
  space_:=create_space_graph(platform_id(),'mint-space','Mint',
    '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}', -- switches and parent rights policy are space facts
    (g->>'account_id')::uuid,owner_); -- switches and parent rights policy are space facts
  doc_:=create_entity_with_profile('document',space_,NULL,'Publishable',NULL,NULL,owner_,'richtext');
  INSERT INTO document(id,doc_type,role) VALUES(doc_,'richtext','standalone');
   FOR r IN SELECT * FROM credential_allowed_role WHERE resource_type='document'
    AND resource_id IS NULL AND actor_type=ROW('exact','guest'::public.authz_entity_type)::public.authz_actor_selector
    AND 'document_draft'::public.authz_content_marker=ANY(blocked_settings) LOOP
    -- The empty overlay inherits the base privacy floor.
    INSERT INTO credential_allowed_role(resource_type,resource_id,role,actor_type,max_holders,
      holder_floor,invitation_target_binding,direct_grant_new_holder)
      VALUES('document',doc_,r.role,ROW('exact','guest'::public.authz_entity_type)::public.authz_actor_selector,1,
        'immediate','none','never');
    actor_:=create_guest_graph(r.role::text,'mint-'||r.role::text,now()+interval '1 day');
    IF NOT EXISTS(SELECT FROM public.authz_credential_role_selection(ARRAY(
      SELECT ROW(doc_,r.role,ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
      FROM entity a WHERE a.id=actor_),false) effective
      WHERE (effective.policy).max_holders=1 AND (effective.policy).blocked_settings='{document_draft}') THEN
      RAISE EXCEPTION 'overlay replaced privacy floor or lost ordinary-column precedence';
    END IF;
    INSERT INTO credential(actor_id,resource_id,role,granted_via)
      VALUES(actor_,doc_,r.role,link_) RETURNING id INTO cid;
    DELETE FROM credential WHERE actor_id=actor_ AND resource_id=doc_;
  END LOOP;
  UPDATE credential_allowed_role SET min_holders=1 WHERE role::public.authz_relation='guest-viewer' AND resource_id=doc_;
  IF pg_temp.privacy_declarations_allow_revocation() THEN
    RAISE EXCEPTION 'effective privacy floor accepted an overlay minimum';
  END IF;
  UPDATE credential_allowed_role SET min_holders=NULL WHERE role::public.authz_relation='guest-viewer' AND resource_id=doc_;
  IF NOT pg_temp.privacy_declarations_allow_revocation() THEN RAISE EXCEPTION 'valid privacy declaration rejected'; END IF;
  RAISE NOTICE 'ok effective_privacy_floor_rejects_overlay_minimum';
  BEGIN
    UPDATE credential_allowed_role SET min_holders=1 WHERE role::public.authz_relation='guest-viewer' AND resource_id IS NULL;
    RAISE EXCEPTION 'blocked role accepted minimum holders';
  EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok privacy_blocked_roles_forbid_minimum_holders'; END;
  DELETE FROM credential_allowed_role WHERE resource_id=doc_ AND role::public.authz_relation IN ('guest-viewer','guest-contributor');
  -- Isolated explicit non-guest role: narrowing inheritance never revokes this grant.
  g:=create_user_graph('mint-member','mint-member@x','Mint','Member','Mint Member'); member_:=(g->>'user_id')::uuid;
  INSERT INTO credential_allowed_role(resource_type,resource_id,role,actor_type,holder_floor,invitation_target_binding,direct_grant_new_holder)
    VALUES('document',doc_,'member',ROW('exact','user'::public.authz_entity_type)::public.authz_actor_selector,'immediate','none','never');
  INSERT INTO credential(actor_id,resource_id,role) VALUES(member_,doc_,'member') RETURNING id INTO cid;
  UPDATE document SET draft_expires_at=now()+interval '1 day' WHERE id=doc_;
  IF NOT EXISTS(SELECT 1 FROM credential WHERE id=cid) THEN
    RAISE EXCEPTION 'draft mirror revoked explicit non-blocked role';
  END IF;
  RAISE NOTICE 'ok draft_marker_preserves_non_guest_explicit_node_grant';
END $$;


-- Payload is fixed by route, not a configurable ID-bearing shape: space_room carries
-- kind/version only; viewer_room may carry changed/resync after the viewer's READ filter.

-- Template model: structural SQL coverage, not runtime intent/seed completion.
-- Enum label order follows the seed vocab files, so the sets compare by name.
-- A stage's default template is a stage_template_default row keyed by the stage choice.
SELECT assert_ok('platform_template_bucket_exists',entity_bucket(platform_id())=platform_id());


-- Scope-less actors have no scope; lock discipline belongs to intent tests, not row triggers.

-- Position cache is derived, never an author-supplied flag. Compare every fixture
-- row with ancestry, including catalog depth zero and ordinary live entities.
DO $$ DECLARE t uuid; b uuid; p uuid; q uuid; d uuid;
BEGIN
 t:=create_entity_with_profile('template',platform_id(),NULL,'Cache proof',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO template(id,kind,settings) VALUES(t,'space','{"level":0}');
 b:=create_space_graph(t,NULL,'Body','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
 p:=create_entity_with_profile('post',b,NULL,'First',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(p,'text'); -- required creator
 q:=create_entity_with_profile('post',b,NULL,'Second',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(q,'text'); -- required creator
 d:=create_entity_with_profile('document',p,NULL,'Moving',NULL,NULL,'00000000-0000-0000-0000-00000000000b','richtext'); INSERT INTO document(id,doc_type,content_version) VALUES(d,'richtext',1); -- required creator
 UPDATE entity SET parent_id=q WHERE id=d;
 IF (SELECT authoring_scope_id FROM entity WHERE id=d) IS DISTINCT FROM t THEN
   RAISE EXCEPTION 'within-template move changed authoring scope'; END IF;
 BEGIN UPDATE entity SET authoring_scope_id=NULL WHERE id=d;
   RAISE EXCEPTION 'client changed position cache';
 EXCEPTION WHEN SQLSTATE 'AKM09' THEN NULL; END;
 BEGIN INSERT INTO entity(entity_type,parent_id,authoring_scope_id,created_by) VALUES('post',b,t,'00000000-0000-0000-0000-00000000000b'); -- required creator
   RAISE EXCEPTION 'client supplied position cache';
 EXCEPTION WHEN SQLSTATE 'AKM09' THEN NULL; END;
 IF EXISTS(SELECT 1 FROM entity e WHERE e.authoring_scope_id IS DISTINCT FROM
   (SELECT a.id FROM entity_ancestors(e.id) a WHERE a.entity_type='template' ORDER BY a.depth LIMIT 1)) THEN
   RAISE EXCEPTION 'authoring position cache differs from recursive derivation'; END IF;
 IF EXISTS(SELECT 1 FROM entity e WHERE authoring(e.id) IS DISTINCT FROM (e.authoring_scope_id IS NOT NULL)) THEN
   RAISE EXCEPTION 'authoring predicate differs from position cache'; END IF;
 RAISE NOTICE 'ok template_position_cache_proof_and_move';
END $$;

SELECT assert_ok('collection_name_collation_declared',EXISTS(
  SELECT 1 FROM pg_collation WHERE oid='public.alkemio_name_primary'::regcollation
    AND collprovider='i' AND colllocale='und-u-ks-level1' AND collisdeterministic));
SELECT assert_ok('subspace_name_collation_declared',EXISTS(
  SELECT 1 FROM pg_collation WHERE oid='"und-x-icu"'::regcollation AND collprovider='i' AND colllocale='und' AND collisdeterministic)
 AND NOT EXISTS(SELECT 1 FROM pg_collation WHERE collname='und-x-icu'
  AND (collprovider<>'i' OR colllocale IS DISTINCT FROM 'und' OR NOT collisdeterministic)));
DO $$ DECLARE kind_ text; type_ uuid; owner_ uuid; host_ uuid; a jsonb;
BEGIN
  a:=create_user_graph('canonical-choice-set-owner','canonical-choice-set@x','Canonical','Owner','Canonical Owner');
  host_:=create_space_graph(platform_id(),'canonical-choice-set-space','Canonical Space','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(a->>'account_id')::uuid,platform_id()); -- switches and parent rights policy are space facts
  FOREACH kind_ IN ARRAY ARRAY['stage','poll_option'] LOOP
    SELECT id INTO type_ FROM attribute_type WHERE namespace='core' AND name=kind_;
    IF ((SELECT options->>'instance_name'='default' FROM attribute_type WHERE id=type_)) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %',kind_||'_canonical_instance_declared'; END IF;
    owner_:=create_entity_with_profile('post',host_,NULL,'Canonical choice_set',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
    INSERT INTO post(id,content_kind) VALUES(owner_,'poll');
    BEGIN
      INSERT INTO choice_set(attribute_type_id,owner_entity_id) VALUES(type_,NULL);
      RAISE EXCEPTION 'ownerless canonical choice_set accepted';
    EXCEPTION WHEN SQLSTATE 'AKV03' THEN NULL; END;
    INSERT INTO choice_set(attribute_type_id,owner_entity_id) VALUES(type_,owner_);
    BEGIN
      INSERT INTO choice_set(attribute_type_id,owner_entity_id,name) VALUES(type_,owner_,'other');
      RAISE EXCEPTION 'noncanonical choice_set accepted';
    EXCEPTION WHEN SQLSTATE 'AKV03' THEN NULL; END;
    BEGIN
      UPDATE choice_set SET name='other' WHERE owner_entity_id=owner_ AND attribute_type_id=type_;
      RAISE EXCEPTION 'renamed canonical choice_set accepted';
    EXCEPTION WHEN SQLSTATE 'AKV03' THEN NULL; END;
    BEGIN
      INSERT INTO choice_set(attribute_type_id,owner_entity_id) VALUES(type_,owner_);
      RAISE EXCEPTION 'duplicate canonical choice_set accepted';
    EXCEPTION WHEN unique_violation THEN NULL; END;
  END LOOP;
 RAISE NOTICE 'ok canonical_stage_and_poll_instances';
END $$;
DO $$ DECLARE a jsonb; s uuid;
BEGIN
 a:=create_user_graph('permission-projection','permission-projection@x','Permission','Owner','Permission Owner');
 s:=create_space_graph(platform_id(),'permission-projection-space','Projection','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(a->>'account_id')::uuid,platform_id()); -- switches and parent rights policy are space facts
 -- the switch is the inherit_membership fact; entity.authz_settings and the settings
 -- JSON CHECKs are dropped, so the JSON-forging and retired-JSON steps left with them.
 UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::public.authz_scalar WHERE entity_id=s AND fact_id='inherit_membership';
 IF (SELECT (value).boolean_value FROM entity_fact WHERE entity_id=s AND fact_id='inherit_membership') IS DISTINCT FROM true THEN RAISE EXCEPTION 'typed permission update lost'; END IF;
 UPDATE entity_fact SET value=ROW('boolean',false,NULL,NULL)::public.authz_scalar WHERE entity_id=s AND fact_id='inherit_membership';
 IF (SELECT (value).boolean_value FROM entity_fact WHERE entity_id=s AND fact_id='inherit_membership') IS DISTINCT FROM false THEN RAISE EXCEPTION 'typed false permission lost'; END IF;
 RAISE NOTICE 'ok space_permission_physical_false_preserved';
 IF EXISTS(SELECT 1 FROM entity_attribute ea JOIN attribute_type t ON t.id=ea.attribute_type_id WHERE t.namespace='core' AND t.name='space_settings') THEN
  RAISE EXCEPTION 'space settings attribute instance exists'; END IF;
 RAISE NOTICE 'ok space_settings_no_attribute_instances';
END $$;
CREATE TEMP TABLE creation_writes(id uuid,op text);
CREATE FUNCTION pg_temp.record_entity_write() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO creation_writes VALUES(NEW.id,TG_OP); RETURN NEW; END $$;
CREATE TRIGGER test_creation_write AFTER INSERT OR UPDATE ON entity FOR EACH ROW EXECUTE FUNCTION pg_temp.record_entity_write();
CREATE TEMP TABLE probe_ids AS SELECT create_space_graph((SELECT id FROM entity WHERE handle='permission-projection-space'),NULL,'One version','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()) AS id; -- switches and parent rights policy are space facts
DO $$ BEGIN
 IF (SELECT count(*) FROM creation_writes WHERE id=(SELECT id FROM probe_ids) AND op='INSERT')<>1
   OR EXISTS(SELECT 1 FROM creation_writes WHERE id=(SELECT id FROM probe_ids) AND op='UPDATE') THEN
  RAISE EXCEPTION 'space_factory_one_entity_version';
 END IF;
 RAISE NOTICE 'ok space_factory_one_entity_version';
END $$;
DO $$ DECLARE p uuid;
BEGIN
 p:=create_entity_with_profile('post',(SELECT id FROM probe_ids),NULL,'One version post',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO post(id,content_kind) VALUES(p,'text');
 IF (SELECT count(*) FROM creation_writes WHERE id=p AND op='INSERT')<>1
   OR EXISTS(SELECT 1 FROM creation_writes WHERE id=p AND op='UPDATE') THEN
  RAISE EXCEPTION 'public_post_factory_one_entity_version';
 END IF;
 RAISE NOTICE 'ok public_post_factory_one_entity_version';
END $$;
DROP TRIGGER test_creation_write ON entity;
DROP TABLE probe_ids,creation_writes;

-- Every declared outbox kind is admitted; there is no producer.enabled switch.

-- SQL is the only mint authority, for identity and every blueprint node.
DO $$ DECLARE candidate uuid;
BEGIN
 BEGIN
  INSERT INTO entity(entity_type,parent_id,handle,created_by) VALUES('user',platform_id(),'official','00000000-0000-0000-0000-00000000000b'); -- required creator
  RAISE EXCEPTION 'newly reserved root word accepted';
 EXCEPTION WHEN SQLSTATE 'AKN03' THEN RAISE NOTICE 'ok t11_reserved_root_insert_refused'; END;
 BEGIN
  -- the all-scope words exempt posts (db/seed/platform/reserved_handle.tsv); a subspace stays refused
  INSERT INTO entity(entity_type,parent_id,handle,created_by) VALUES('space','00000000-0000-0000-0000-000000000020','collaboration','00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'all-scope word accepted below a space';
 EXCEPTION WHEN SQLSTATE 'AKN03' THEN RAISE NOTICE 'ok t11_reserved_nested_insert_refused'; END;
 INSERT INTO entity(entity_type,parent_id,handle,created_by) VALUES('post','00000000-0000-0000-0000-000000000020','project-notes','00000000-0000-0000-0000-00000000000b') RETURNING id INTO candidate; -- required creator
 IF NOT EXISTS(SELECT FROM entity WHERE id=candidate AND handle='project-notes') THEN
  RAISE EXCEPTION 'non-reserved handle was not admitted'; END IF;
 RAISE NOTICE 'ok t11_nonreserved_handle_insert_admitted';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- reserved_handle is the one place (148 root, 16 all, 5 space/post rows; only (all, releases) exempts
-- forum_category beside posts); the options copy left (db/seed/platform/reserved_handle.tsv).
-- A subspace below the second level repeats the opportunities segment.
SELECT assert_ok('space_route_repeats_opportunities_below_l2',(SELECT array_agg(prefix[1] ORDER BY l) FROM generate_series(1,3) l
 CROSS JOIN LATERAL entity_route_rules('space',NULL,NULL,l) r WHERE r.child_type='space')=ARRAY['challenges','opportunities','opportunities']);
SELECT assert_ok('root_reserved_handles_unused',NOT EXISTS(SELECT 1 FROM entity
 WHERE authoring_scope_id IS NULL AND handle IS NOT NULL AND NOT handle_allowed(entity_type,parent_id,handle)));
DO $$ DECLARE g jsonb; u uuid; s uuid; other_space uuid; form_ uuid; draft_ uuid; ordinary uuid;
  bp jsonb; result jsonb; attr_ text; mode_ text; candidate uuid; first_ uuid; second_ uuid; h text; doc_kind public.authz_entity_kind; adopt_node jsonb;
BEGIN
 g:=create_user_graph(NULL,'factory-create@x','Factory','Create','Factory Create');u:=(g->>'user_id')::uuid;
 s:=create_space_graph(platform_id(),NULL,'Factory Space','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,u); -- switches and parent rights policy are space facts
 other_space:=create_space_graph(s,NULL,'Other','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,u); -- switches and parent rights policy are space facts
 first_:=create_entity_with_profile('post',s,NULL,'Repeat',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(first_,'text'); -- required creator
 second_:=create_entity_with_profile('post',s,NULL,'Repeat',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(second_,'text'); -- required creator
 IF ((SELECT handle='repeat-1' FROM entity WHERE id=second_)) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %','factory_handle_suffix_starts_at_one'; END IF;
 RAISE NOTICE 'ok factory_handle_suffix_starts_at_one';
 UPDATE entity SET handle='renamed-repeat' WHERE id=first_;
 candidate:=create_entity_with_profile('post',s,NULL,'Repeat',p_created_by=>'00000000-0000-0000-0000-00000000000b');INSERT INTO post(id,content_kind) VALUES(candidate,'text'); -- required creator
 IF ((SELECT handle='repeat' FROM entity WHERE id=candidate)) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %','factory_mint_reuses_released_handle'; END IF;
 RAISE NOTICE 'ok factory_mint_reuses_released_handle';
 BEGIN PERFORM create_space_graph(platform_id(),'admin','Reserved create','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,platform_id()); -- switches and parent rights policy are space facts
   RAISE EXCEPTION 'reserved root create accepted';
 EXCEPTION WHEN SQLSTATE 'AKN03' THEN RAISE NOTICE 'ok factory_reserved_root_create_rejected'; END;
 candidate:=create_entity_with_profile('space',platform_id(),NULL,'Admin',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO space(id,account_id) VALUES(candidate,(g->>'account_id')::uuid); -- the switches are facts, not columns
 IF ((SELECT handle='admin-1' FROM entity WHERE id=candidate)) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %','factory_root_reserved_slug_suffix'; END IF;
 RAISE NOTICE 'ok factory_root_reserved_slug_suffix';
 FOREACH h IN ARRAY ARRAY['admin','UPPER','a--b','two words',repeat('x',65)] LOOP
  BEGIN UPDATE entity SET handle=h WHERE id=candidate;
    RAISE EXCEPTION 'invalid explicit handle accepted';
  EXCEPTION WHEN SQLSTATE 'AKN03' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok explicit_handle_uses_sql_rule';
 candidate:=create_entity_with_profile('post',s,NULL,repeat('a',100),p_created_by=>'00000000-0000-0000-0000-00000000000b');INSERT INTO post(id,content_kind) VALUES(candidate,'text'); -- required creator
 first_:=create_entity_with_profile('post',s,NULL,repeat('a',100),p_created_by=>'00000000-0000-0000-0000-00000000000b');INSERT INTO post(id,content_kind) VALUES(first_,'text'); -- required creator
 IF ((SELECT length(handle)=64 AND right(handle,2)='-1' FROM entity WHERE id=first_)) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %','factory_handle_length_and_suffix'; END IF;
 RAISE NOTICE 'ok factory_handle_length_and_suffix';

 BEGIN PERFORM create_entity_with_profile('document',s,NULL,'Missing kind',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
  RAISE EXCEPTION 'document factory accepted missing kind';
 EXCEPTION WHEN SQLSTATE 'AKN03' THEN RAISE NOTICE 'ok document_factory_kind_required'; END;
 draft_:=create_entity_with_profile('document',s,NULL,'Draft',NULL,NULL,u,'richtext');
 INSERT INTO document(id,doc_type,role,draft_expires_at,content_version) VALUES(draft_,'richtext','standalone',now()+interval '1 hour',3);
 IF (SELECT handle FROM entity WHERE id=draft_) IS DISTINCT FROM 'draft' THEN RAISE EXCEPTION 'draft factory did not mint'; END IF;
 RAISE NOTICE 'ok factory_draft_has_handle_before_adoption';
 FOREACH doc_kind IN ARRAY ARRAY['richtext','excalidraw','office_text','office_sheet','office_slides','office_drawing','pdf']::public.authz_entity_kind[] LOOP
  candidate:=create_entity_with_profile('document',s,NULL,'Kind handle',NULL,NULL,u,
    p_detail=>jsonb_build_object('doc_type',doc_kind));
  IF ((
   SELECT (handle IS NOT NULL)=(doc_kind IN ('richtext','excalidraw')) FROM entity WHERE id=candidate)) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %','factory_document_addressability_'||doc_kind; END IF;
 END LOOP;
 RAISE NOTICE 'ok document_physical_addressability_all_kinds';
 FOR doc_kind IN SELECT k.key::public.authz_entity_kind FROM entity_type_config c
   CROSS JOIN LATERAL jsonb_each_text(c.options->'handle_by_kind') k
   WHERE c.entity_type='document' AND k.value='none' LOOP
  BEGIN
   PERFORM create_entity_with_profile('document',s,'explicit-handle','No handle',NULL,NULL,u,doc_kind);
   RAISE EXCEPTION 'non-addressable document accepted explicit handle';
  EXCEPTION WHEN SQLSTATE 'AKN03' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok factory_nonaddressable_document_explicit_handle_refused';
END $$;
-- Pack and hub handles are minted platform-wide per type (uq_entity_pack_hub_handle),
-- so a second hosting account's equal name takes the next suffix.
DO $$ DECLARE a_ uuid; b_ uuid; t_ public.authz_entity_type;
BEGIN
 a_:=(create_user_graph(NULL,'seedgap-mint-a@x','Mint','A','Mint A')->>'account_id')::uuid;
 b_:=(create_user_graph(NULL,'seedgap-mint-b@x','Mint','B','Mint B')->>'account_id')::uuid;
 FOREACH t_ IN ARRAY ARRAY['innovation_pack','innovation_hub']::public.authz_entity_type[] LOOP
  PERFORM create_entity_with_profile(t_,a_,NULL,'Shared Name',p_created_by=>'00000000-0000-0000-0000-00000000000b');
  IF mint_handle(t_,b_,'Shared Name') IS DISTINCT FROM 'shared-name-1' THEN
   RAISE EXCEPTION 'assertion failed: % handle minted under another account is taken',t_; END IF;
 END LOOP;
 RAISE NOTICE 'ok pack_hub_handle_minted_platform_wide';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;

SELECT assert_ok('platform_handle_absent', (SELECT handle IS NULL FROM entity WHERE id=platform_id()));



-- Notification configuration is not producer admission.
-- Every declared outbox kind is admitted; there is no producer.enabled switch.
-- Every creation quota is consumed; unknown names never silently disable a gate.


DO $$
DECLARE a jsonb; b jsonb; account_ uuid; destination_ uuid; base_ uuid; extras uuid[];
BEGIN
 INSERT INTO license_plan(name,scope,enabled,auto_assign_to) VALUES
   ('guard-org-auto','account',true,'{organization}'),
   ('guard-space-user-auto','space',true,'{user}'),
   ('guard-disabled-user-auto','account',false,'{user}');
 SELECT array_agg(id) INTO extras FROM license_plan WHERE name IN
   ('guard-org-auto','guard-space-user-auto','guard-disabled-user-auto');
 a:=create_user_graph('floor-selection','floor-selection@x','Floor','Selection','Floor Selection');
 account_:=(a->>'account_id')::uuid;
 SELECT id INTO base_ FROM license_plan WHERE name='Base account';
 IF (SELECT array_agg(plan_id) FROM plan_assignment WHERE target_entity_id=account_) IS DISTINCT FROM ARRAY[base_] THEN
   RAISE EXCEPTION 'assertion failed: base_assignment_filters_owner_scope_enabled';
 END IF;
 RAISE NOTICE 'ok base_assignment_filters_owner_scope_enabled';
 b:=create_user_graph('floor-move-destination','floor-move@x','Floor','Destination','Floor Destination');
 destination_:=(b->>'account_id')::uuid;
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent DEFERRED;


 DELETE FROM license_plan WHERE id=ANY(extras);
END $$;



DO $$
DECLARE g jsonb; owner_ uuid; account_ uuid; source_ uuid; destination_ uuid;
 child_ uuid;
 root_plan uuid; extra_plan uuid; account_plan uuid; local_plan uuid;
BEGIN
 g:=create_user_graph('transfer-owner','transfer-owner@x','Transfer','Owner','Transfer Owner');
 owner_:=(g->>'user_id')::uuid; account_:=(g->>'account_id')::uuid;
 source_:=create_space_graph(platform_id(),'transfer-source','Source','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,owner_); -- switches and parent rights policy are space facts
 destination_:=create_space_graph(platform_id(),'transfer-destination','Destination','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,owner_); -- switches and parent rights policy are space facts
 child_:=create_space_graph(destination_,NULL,'Destination child','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,owner_); -- switches and parent rights policy are space facts
 INSERT INTO license_plan(name,scope) VALUES('Transfer account office','account') RETURNING id INTO account_plan;
 INSERT INTO plan_entitlement VALUES(account_plan,'space-flag-office-documents',NULL);
 INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(account_plan,account_);
 IF (NOT EXISTS(SELECT 1 FROM space_entitlements(child_))) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_ignores_account_assignment'; END IF;
 RAISE NOTICE 'ok space_entitlement_ignores_account_assignment';
 INSERT INTO license_plan(name,scope) VALUES('Transfer child office','space') RETURNING id INTO local_plan;
 INSERT INTO plan_entitlement VALUES(local_plan,'space-flag-office-documents',NULL);
 INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(local_plan,child_);
 IF (NOT EXISTS(SELECT 1 FROM space_entitlements(child_))) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_ignores_child_assignment'; END IF;
 RAISE NOTICE 'ok space_entitlement_ignores_child_assignment';
 INSERT INTO license_plan(name,scope) VALUES('Transfer root office','space') RETURNING id INTO root_plan;
 INSERT INTO plan_entitlement VALUES(root_plan,'space-flag-office-documents',2);
 INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(root_plan,destination_);
 INSERT INTO license_plan(name,scope) VALUES('Transfer root second','space') RETURNING id INTO extra_plan;
 INSERT INTO plan_entitlement VALUES(extra_plan,'space-flag-office-documents',5);
 INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(extra_plan,destination_);
 IF ((SELECT quantity IS NULL FROM space_entitlements(child_) WHERE entitlement='space-flag-office-documents')) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_numeric_is_flag'; END IF;
 RAISE NOTICE 'ok space_entitlement_numeric_is_flag';
 UPDATE plan_entitlement SET quantity=NULL WHERE plan_id=root_plan;
 IF ((SELECT quantity IS NULL FROM space_entitlements(child_) WHERE entitlement='space-flag-office-documents')) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_null_is_top'; END IF;
 RAISE NOTICE 'ok space_entitlement_null_is_top';
 UPDATE license_plan SET enabled=false WHERE id=root_plan;
 UPDATE plan_assignment SET expires_at=now() WHERE plan_id=extra_plan;
 IF (NOT EXISTS(SELECT 1 FROM space_entitlements(child_))) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_disabled_expired_denied'; END IF;
 RAISE NOTICE 'ok space_entitlement_disabled_expired_denied';

END $$;


-- Document type keys match the CHECK declaration; engine lookup has one owner.

DO $$
DECLARE g jsonb; u uuid; a uuid; s uuid; p uuid; response uuid; d uuid; catalog uuid; templ_space uuid;
 bad jsonb; plan_ uuid; other_ uuid;
BEGIN
 g:=create_user_graph('transfer-r2','transfer-r2@x','R2','Owner','R2 Owner');
 u:=(g->>'user_id')::uuid; a:=(g->>'account_id')::uuid;
 s:=create_space_graph(platform_id(),'transfer-r2-space','R2 space','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,u); -- switches and parent rights policy are space facts
 p:=create_entity_with_profile('post',s,NULL,'Text responses',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO post(id,content_kind,response_kind) VALUES(p,'text','text');
 BEGIN UPDATE post SET response_kind='task' WHERE id=p;
   RAISE EXCEPTION 'response kind alone changed';
 EXCEPTION WHEN SQLSTATE 'AKP04' THEN RAISE NOTICE 'ok response_kind_only_immutable'; END;

 p:=create_entity_with_profile('post',s,NULL,'Allowed document responses',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 FOREACH bad IN ARRAY ARRAY['{}','{"allowed_document_types":[]}','{"allowed_document_types":null}',
  '{"allowed_document_types":["unknown"]}','{"allowed_document_types":["richtext","richtext"]}',
  '{"allowed_document_types":[1]}']::jsonb[] LOOP
  BEGIN INSERT INTO post(id,content_kind,response_kind,response_policy) VALUES(p,'text','document',bad);
    RAISE EXCEPTION 'accepted invalid document response policy %',bad;
  EXCEPTION WHEN SQLSTATE 'AKP03' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok document_response_policy_requires_declared_unique_types';
 BEGIN INSERT INTO post(id,content_kind,response_kind,response_policy)
   VALUES(p,'text','text','{"allowed_document_types":["richtext"]}');
   RAISE EXCEPTION 'allowed types on non-document policy accepted';
 EXCEPTION WHEN SQLSTATE 'AKP03' THEN RAISE NOTICE 'ok document_types_forbidden_on_other_responses'; END;
 INSERT INTO post(id,content_kind,response_kind,response_policy)
   VALUES(p,'text','document','{"allowed_document_types":["office_text"]}');
 BEGIN UPDATE post SET response_policy='{"allowed_document_types":["richtext"]}' WHERE id=p;
   RAISE EXCEPTION 'allowed types changed';
 EXCEPTION WHEN SQLSTATE 'AKP04' THEN RAISE NOTICE 'ok document_types_immutable'; END;
 BEGIN UPDATE post SET response_kind='text',response_policy='{}' WHERE id=p;
   RAISE EXCEPTION 'response kind changed';
 EXCEPTION WHEN SQLSTATE 'AKP04' THEN RAISE NOTICE 'ok response_kind_immutable'; END;
 d:=create_entity_with_profile('document',s,NULL,'Declared engine',NULL,NULL,'00000000-0000-0000-0000-00000000000b','richtext'); -- required creator
 BEGIN PERFORM document_engine('unknown'); RAISE EXCEPTION 'unknown document type accepted';
 EXCEPTION WHEN invalid_text_representation THEN RAISE NOTICE 'ok document_kind_unknown_enum_rejected'; END;
 BEGIN PERFORM document_engine('space'::public.authz_entity_kind); RAISE EXCEPTION 'undeclared document type accepted'; -- no organization kind label
 EXCEPTION WHEN SQLSTATE 'AKP03' THEN RAISE NOTICE 'ok document_engine_undeclared_rejected'; END;
 INSERT INTO document(id,doc_type) VALUES(d,'richtext');
 d:=create_entity_with_profile('post',p,NULL,'Office response',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO post(id,content_kind) VALUES(d,'document');

 response:=create_entity_with_profile('document',d,NULL,'Office content',NULL,NULL,'00000000-0000-0000-0000-00000000000b','office_text'); -- required creator
 INSERT INTO document(id,doc_type) VALUES(response,'office_text');
 other_:=create_entity_with_profile('post',s,NULL,'Move destination memo only',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO post(id,content_kind,response_kind,response_policy)
   VALUES(other_,'text','document','{"allowed_document_types":["richtext"]}');
 catalog:=create_entity_with_profile('post',other_,NULL,'Memo response receiving direct document',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO post(id,content_kind) VALUES(catalog,'document');

 other_:=create_entity_with_profile('post',s,NULL,'Move destination office',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO post(id,content_kind,response_kind,response_policy)
   VALUES(other_,'text','document','{"allowed_document_types":["office_text"]}');
 UPDATE entity SET parent_id=other_ WHERE id=d;
 IF ((SELECT parent_id=other_ FROM entity WHERE id=d)) IS NOT TRUE THEN
   RAISE EXCEPTION 'assertion failed: response_reparent_allowed_document_type'; END IF;
 RAISE NOTICE 'ok response_reparent_allowed_document_type';
 other_:=create_space_graph(platform_id(),'transfer-r2-other','Other hosted root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,u); -- switches and parent rights policy are space facts
 INSERT INTO license_plan(name,scope) VALUES('R2 second root','space') RETURNING id INTO plan_;
 INSERT INTO plan_entitlement VALUES(plan_,'space-flag-office-documents',NULL);
 INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(plan_,other_);
 IF (NOT EXISTS(SELECT FROM space_entitlements(s)) AND EXISTS(SELECT FROM space_entitlements(other_))) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_requested_root_isolation'; END IF;
 RAISE NOTICE 'ok space_entitlement_requested_root_isolation';
 INSERT INTO license_plan(name,scope) VALUES('R2 account plan on root','account') RETURNING id INTO plan_;
 INSERT INTO plan_entitlement VALUES(plan_,'space-flag-office-documents',NULL);
 BEGIN
  INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(plan_,s);
  RAISE EXCEPTION 'wrong scope accepted';
 EXCEPTION WHEN SQLSTATE 'AKL02' THEN NULL; END;
 IF (NOT EXISTS(SELECT FROM space_entitlements(s))) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_rejects_account_scope_on_root'; END IF;
 RAISE NOTICE 'ok space_entitlement_rejects_account_scope_on_root';
 INSERT INTO license_plan(name,scope) VALUES('R2 space plan on account','space') RETURNING id INTO plan_;
 INSERT INTO plan_entitlement VALUES(plan_,'space-flag-office-documents',NULL);
 BEGIN
  INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(plan_,a);
  RAISE EXCEPTION 'wrong scope accepted';
 EXCEPTION WHEN SQLSTATE 'AKL02' THEN NULL; END;
 IF (NOT EXISTS(SELECT FROM space_entitlements(s))) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_rejects_space_plan_on_account'; END IF;
 RAISE NOTICE 'ok space_entitlement_rejects_space_plan_on_account';
 INSERT INTO license_plan(name,scope) VALUES('R2 account name on space','space') RETURNING id INTO plan_;
 INSERT INTO plan_entitlement VALUES(plan_,'account-innovation-pack',7);
 INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(plan_,s);
 IF (NOT EXISTS(SELECT FROM space_entitlements(s))) IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: space_entitlement_ignores_account_name'; END IF;
 RAISE NOTICE 'ok space_entitlement_ignores_account_name';
END $$;
DO $$ DECLARE graph jsonb; owner_ uuid; account_ uuid;
BEGIN
 graph:=create_user_graph(NULL,'owner-basis@example.test','Owner','Basis','Owner basis');
 owner_:=(graph->>'user_id')::uuid; account_:=(graph->>'account_id')::uuid;
 BEGIN
   INSERT INTO credential(actor_id,resource_id,role) VALUES(owner_,account_,'owner');
   RAISE EXCEPTION 'second basis admitted';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 IF (SELECT count(*) FROM credential WHERE resource_id=account_ AND role::public.authz_relation='owner')<>1 THEN
   RAISE EXCEPTION 'single basis count changed'; END IF;
 RAISE NOTICE 'ok credential_single_basis_unique';
END $$;
DO $$
DECLARE o uuid; bad jsonb;
BEGIN
 o:=create_entity_with_profile('organization',platform_id(),NULL,'Owner R2 organization',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO organization(id) VALUES(o);
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent DEFERRED;
 BEGIN
   INSERT INTO credential_allowed_role(resource_type,resource_id,role,actor_type,holder_floor,invitation_target_binding,direct_grant_new_holder)
    VALUES('organization',o,'owner',ROW('exact','user'::public.authz_entity_type)::public.authz_actor_selector,'later','none','never');
   RAISE EXCEPTION 'unknown typed holder floor accepted';
 EXCEPTION WHEN invalid_text_representation THEN RAISE NOTICE 'ok holder_floor_unknown_enum_rejected'; END;
 FOREACH bad IN ARRAY ARRAY['{"minimum_check":"later"}','{"typo":1}',
  '{"minimum_check":"deferred"}','{"owner_relation":"parent"}',
  '{"minimum_check":null}','{"minimum_check":"immediate","owner_relation":"parent"}']::jsonb[] LOOP
  BEGIN
   INSERT INTO credential_allowed_role(resource_type,resource_id,role,actor_type,min_holders,options,holder_floor,invitation_target_binding,direct_grant_new_holder)
    VALUES('organization',o,'owner',ROW('exact','user'::public.authz_entity_type)::public.authz_actor_selector,1,bad,'immediate','none','never');
   RAISE EXCEPTION 'invalid options accepted %',bad;
  EXCEPTION WHEN check_violation THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok credential_floor_options_invalid_write_rejected';
END $$;


-- Input-only values require a declared transforming post owner.
-- The startup loader additionally proves every name resolves to a registered PostHandler;
-- a pending.txt entry cannot transform submissions.

-- Edit schemas must select existing content, never a second blueprint grammar.


-- A parent-aligned owner is exactly one holder, never an empty or per-actor-type floor.
DO $$ BEGIN
 BEGIN UPDATE credential_allowed_role SET min_holders=0 WHERE resource_type='account' AND role::public.authz_relation='owner';
   RAISE EXCEPTION 'zero parent-aligned minimum accepted';
 EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok parent_owner_zero_minimum_rejected'; END;
 BEGIN UPDATE credential_allowed_role SET min_holders=2 WHERE resource_type='account' AND role::public.authz_relation='owner';
   RAISE EXCEPTION 'unsatisfiable parent-aligned minimum accepted';
 EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok parent_owner_minimum_above_maximum_rejected'; END;
 BEGIN UPDATE credential_allowed_role SET max_holders=NULL WHERE resource_type='account' AND role::public.authz_relation='owner';
   RAISE EXCEPTION 'unbounded parent-aligned maximum accepted';
 EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok parent_owner_unbounded_maximum_rejected'; END;
 BEGIN UPDATE credential_allowed_role SET count_scope='actor_type' WHERE resource_type='account' AND role::public.authz_relation='owner';
   RAISE EXCEPTION 'per-type parent-aligned count accepted';
 EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok parent_owner_actor_type_count_rejected'; END;
END $$;

-- Exact coverage includes entity/space/organization/user and specialization-only targets.




-- The six matrix.* outbox kinds are not seeded (Synapse is gone).

-- core.link_role social is one role per network: linkedin, bsky, github.
-- The platform options lose matrix, the Synapse-era producer.
SELECT assert_ok('matrix_mxc_not_portable', NOT (public.link_protocol_role('mxc')=ANY(public.blueprint_link_roles())));
-- Independent file fixture runs in its own actor transaction below.



-- These declarations narrow ordinary intent writes; SQL still supplies every privilege verdict.
-- One admin-list privilege per listed type and VC memberships read at READ_META.
-- The VC face (displayName, avatar, tagline, description, url, location) at READ_META as the organization's;
-- legacy keeps a VC profile publicly readable like a user's (virtual.contributor.service.authorization.ts:109-126).
SELECT assert_ok('actor_kind_declarations_exact',
 (SELECT jsonb_object_agg(entity_type,jsonb_build_object('read',(SELECT jsonb_object_agg(r.field,r.privilege) FROM unnest(read_field_privileges) r),'list',to_jsonb(admin_list_privilege),'identity',options->'identity_fields'))-'organization'
  FROM entity_type_config WHERE entity_type IN ('user','virtual_contributor','organization'))
 ='{"user":{"read":{"actors":"READ_USERS","account":"READ_ACTOR_ACCOUNT","apiKeys":"READ_USER_AUTHENTICATION","assistant_capabilities":"READ_USER_SETTINGS","credentialTypes":"READ_USER_AUTHENTICATION","oidcProviders":"READ_USER_AUTHENTICATION","firstName":"READ","lastName":"READ","skills":"READ_META","keywords":"READ_META","links":"READ_META","location":"READ_META","email":"READ_USER_PII","identityEmail":"READ_USER_PII","phone":"READ_USER_PII","settings":"READ_USER_SETTINGS","settings.email_contact":"READ_USER_SETTINGS","settings.user_contact":"READ_USER_SETTINGS","settings.home_space.id":"READ_USER_SETTINGS","organizations":"READ_USERS","memberships":"READ_USERS","hosted":"READ_USERS","id":"READ_META","entityType":"READ_META","actorType":"READ_META","about":"READ_META","displayName":"READ_META","tagline":"READ_META","url":"READ_META","notificationPrefs":"READ_USER_SETTINGS","ancestors":"READ_META","closestReadable":"READ_META","space":"READ_META","homepage":"READ_META","description":"READ_META","avatar":"READ_META","tags":"READ_META","avatar.file.id":"READ_META","avatar.file.url":"READ_META","avatar.file.mime":"READ_META","avatar.file.size":"READ_META","avatar.alt":"READ_META","links.id":"READ_META","links.title":"READ_META","links.uri":"READ_META","links.description":"READ_META","links.role":"READ_META","links.sortOrder":"READ_META","location.city":"READ_META","location.country":"READ_META","location.addressLine1":"READ_USER_SETTINGS","location.addressLine2":"READ_USER_SETTINGS","location.stateOrProvince":"READ_USER_SETTINGS","location.postalCode":"READ_USER_SETTINGS","location.geoLocation":"READ_META","location.geoLocation.latitude":"READ_META","location.geoLocation.longitude":"READ_META","location.lat":"READ_META","location.lng":"READ_META"},"list":"PLATFORM_LIST_USERS","identity":{"firstName":"first_name","lastName":"last_name","phone":"phone"}},"virtual_contributor":{"read":{"displayName":"READ_META","avatar":"READ_META","tagline":"READ_META","description":"READ_META","url":"READ_META","location":"READ_META","kind":"READ_META","keywords":"READ","links":"READ","listed":"READ","account":"READ","engine":"READ","knowledgeContentsVisible":"UPDATE","knowledgeDescription":"READ","knowledgeKind":"READ","knowledge":"READ","modelCard":"READ","searchVisibility":"READ","settings":"READ","memberships":"READ_META","ancestors":"READ_META","closestReadable":"READ_META","space":"READ_META","homepage":"READ_META","promote":"PLATFORM_PROMOTE_MANAGE"},"list":"PLATFORM_LIST_VIRTUAL_CONTRIBUTORS","identity":{}}}'::jsonb
 AND (SELECT admin_list_privilege='PLATFORM_LIST_ORGANIZATIONS' AND options->'identity_fields'='{"legalName":"legal_name","domain":"domain","website":"website","contactEmail":"contact_email"}'::jsonb
      FROM entity_type_config WHERE entity_type='organization'));
-- every declared identity column exists in the kind's specialization table, so a declaration cannot name a column the writer would trip over
-- a listable kind is a real actor kind with a profile and a specialization table
-- innovation_pack and innovation_hub carry an admin list and are not actors.
-- Every relation is declared as steps numbered from 1 without gaps, and every step
-- condition is a group with predicates; the evaluator walks only these rows (rules/authz_path_step.tsv).
-- document_types lose preview and preview_extensions_by_mime; previews are rendered on the backend.
-- A template's sources are the typed context rows library_import CREATE+READ and content_capture
-- CREATE+UPDATE; options.creation_rules is gone.


-- One services entry, the system actor's: it uploads the whiteboard preview the collab service renders
-- and asserts the human pair of a document snapshot.




-- Physical parked-identity invariants remain independently of any parking command.
DO $$ DECLARE core_ uuid:='00000000-0000-0000-0000-00000000000b';
 actor_ uuid; guest_ uuid; missing_ uuid; org_ uuid; kept_ jsonb; org_kept_ jsonb; device_type_ uuid; family_ jsonb;
 executor_ text:=current_setting('app.actor',true); requester_ text:=current_setting('app.requester',true);
BEGIN
 PERFORM set_config('app.actor','',true),set_config('app.requester',core_::text,true); PERFORM set_write_actor(core_);
 actor_:=create_entity_with_profile('user',platform_id(),'parking-shape','Physical parking fixture',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO "user"(id,email,first_name,terms,email_verified)
  VALUES(actor_,'parking-shape@example.test','Physical',true,true);
 INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
  VALUES(actor_,'kratos','parking-shape-'||actor_,'bound',now());
 SELECT to_jsonb(u)-'id'||jsonb_build_object('handle','parking-shape') INTO kept_ FROM "user" u WHERE id=actor_;
 BEGIN
  INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
   VALUES(actor_,'user','kept',statement_timestamp(),core_,'{}');
  RAISE EXCEPTION 'kept snapshot did not match the live specialization';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_source_snapshot_enforced'; END;
 INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
  VALUES(actor_,'user','kept',statement_timestamp(),core_,kept_);
 BEGIN
  SET CONSTRAINTS parked_actor_shape IMMEDIATE;
  RAISE EXCEPTION 'parking row admitted beside its live specialization';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_live_specialization_shape_refused'; END;
 UPDATE entity SET entity_type='parked_actor',handle='erased-'||id::text WHERE id=actor_;
 DELETE FROM "user" WHERE id=actor_;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,user_parking_shape IMMEDIATE;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,user_parking_shape DEFERRED;
 IF actor_active(actor_) OR EXISTS(SELECT FROM credential WHERE actor_id=actor_ OR resource_id=actor_)
  OR NOT EXISTS(SELECT FROM identity_binding WHERE actor_id=actor_ AND state='bound') THEN
  RAISE EXCEPTION 'parked shape lost inactivity, grant absence or retained identity'; END IF;
 RAISE NOTICE 'ok parking_inactive_shape_retains_identity';
 BEGIN
  INSERT INTO credential(actor_id,resource_id,role) VALUES(actor_,platform_id(),'users-admin');
  RAISE EXCEPTION 'parked actor received a credential';
 EXCEPTION WHEN SQLSTATE 'AKR01' THEN RAISE NOTICE 'ok parking_refuses_new_grants'; END;
 BEGIN
  UPDATE parked_actor SET retained='{}' WHERE id=actor_;
  RAISE EXCEPTION 'retained snapshot changed';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_snapshot_immutable'; END;
 BEGIN
  UPDATE parked_actor SET mode='scrub',retained='{}',verified_by=NULL WHERE id=actor_;
  BEGIN
   UPDATE parked_actor SET mode='kept',retained=kept_ WHERE id=actor_;
   RAISE EXCEPTION 'scrub shape became kept';
  EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_scrub_shape_irreversible'; END;
  RAISE EXCEPTION 'rollback physical mode fixture' USING ERRCODE='P0099';
 EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END;
 BEGIN
  INSERT INTO entity(entity_type,parent_id,handle,created_by) VALUES('parked_actor',platform_id(),'missing-parking-record','00000000-0000-0000-0000-00000000000b') RETURNING id INTO missing_; -- required creator
  UPDATE entity SET entity_type='parked_actor' WHERE id=missing_;
  SET CONSTRAINTS entity_parking_shape IMMEDIATE;
  RAISE EXCEPTION 'parked entity lost its record';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_record_required'; END;
 BEGIN
  INSERT INTO "user"(id,email) VALUES(actor_,'changed-snapshot@example.test');
  RAISE EXCEPTION 'restore replaced retained values';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_restore_snapshot_enforced'; END;
 SELECT id INTO device_type_ FROM attribute_type WHERE namespace='core' AND name='matrix_device';
 family_:=jsonb_build_object('requester',actor_,'provider_subject',uuidv7(),'consent_request_id',uuidv7(),
  'client_id','parking-shape','bound_at','2026-10-23T00:00:00Z','state','live');
 BEGIN
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
   VALUES(actor_,actor_,device_type_,'late-live-device',family_);
  SET CONSTRAINTS actor_state_parking_shape IMMEDIATE;
  RAISE EXCEPTION 'parked shape admitted retained live state';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_shape_refuses_retained_live_state'; END;
 INSERT INTO "user" SELECT * FROM jsonb_populate_record(NULL::"user",(kept_-'handle')||jsonb_build_object('id',actor_));
 UPDATE entity SET entity_type='user',handle=kept_->>'handle' WHERE id=actor_;
 DELETE FROM parked_actor WHERE id=actor_;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,user_parking_shape IMMEDIATE;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,user_parking_shape DEFERRED;
 IF NOT EXISTS(SELECT FROM "user" WHERE id=actor_ AND email='parking-shape@example.test' AND terms AND email_verified)
  OR EXISTS(SELECT FROM credential WHERE actor_id=actor_ OR resource_id=actor_) THEN
  RAISE EXCEPTION 'retained specialization shape changed or gained credentials'; END IF;
 RAISE NOTICE 'ok parking_restore_retained_shape_without_memberships';
 org_:=create_entity_with_profile('organization',platform_id(),'parking-org-shape','Organization shape',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO organization(id,legal_name) VALUES(org_,'Retained legal name');
 -- verified is manually_verified, reached through verification_pending
 UPDATE organization SET verification_state='verification_pending' WHERE id=org_;
 UPDATE organization SET verification_state='manually_verified',verified_at=now(),verified_by=actor_ WHERE id=org_;
 SELECT (to_jsonb(o)-ARRAY['id','verified_by'])||jsonb_build_object('handle','parking-org-shape')
  INTO org_kept_ FROM organization o WHERE id=org_;
 INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained,verified_by)
  VALUES(org_,'organization','kept',statement_timestamp(),core_,org_kept_,actor_);
 UPDATE entity SET entity_type='parked_actor',handle='erased-'||id::text WHERE id=org_;
 DELETE FROM organization WHERE id=org_;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,organization_parking_shape IMMEDIATE;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,organization_parking_shape DEFERRED;
 IF NOT EXISTS(SELECT FROM parked_actor WHERE id=org_ AND verified_by=actor_
  AND NOT retained ? 'verified_by' AND NOT retained ? 'id' AND retained->>'legal_name'='Retained legal name') THEN
  RAISE EXCEPTION 'organization retained provenance lost its FK shape'; END IF;
 RAISE NOTICE 'ok parking_organization_provenance_is_fk';
 BEGIN
  INSERT INTO organization SELECT * FROM jsonb_populate_record(NULL::organization,org_kept_-'handle'||jsonb_build_object('id',org_));
  RAISE EXCEPTION 'organization restore changed retained verifier';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_organization_verifier_shape_enforced'; END;
 INSERT INTO organization SELECT * FROM jsonb_populate_record(NULL::organization,
  (org_kept_-'handle')||jsonb_build_object('id',org_,'verified_by',actor_));
 UPDATE entity SET entity_type='organization',handle=org_kept_->>'handle' WHERE id=org_;
 DELETE FROM parked_actor WHERE id=org_;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,organization_parking_shape IMMEDIATE;
 SET CONSTRAINTS parked_actor_shape,entity_parking_shape,organization_parking_shape DEFERRED;
 IF NOT EXISTS(SELECT FROM organization WHERE id=org_ AND verified_by=actor_ AND verification_state='manually_verified')
  OR EXISTS(SELECT FROM credential WHERE resource_id=org_) THEN
  RAISE EXCEPTION 'organization retained shape changed or gained members'; END IF;
 RAISE NOTICE 'ok parking_organization_restore_retained_shape_without_members';
 guest_:=create_guest_graph('Shape guest','parking-shape-session',now()+interval '1 hour');
 BEGIN
  UPDATE entity SET entity_type='parked_actor',handle='erased-'||id::text WHERE id=guest_;
  SET CONSTRAINTS entity_parking_shape IMMEDIATE;
  RAISE EXCEPTION 'guest changed type without a parking record';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_recordless_transition_refused'; END;
 BEGIN
  INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
  SELECT guest_,'guest','kept',statement_timestamp(),core_,
   (to_jsonb(g)-'id')||jsonb_build_object('handle',e.handle) FROM guest g JOIN entity e ON e.id=g.id WHERE g.id=guest_;
  RAISE NOTICE 'ok parking_guest_kept_shape_admitted'; -- guests are always KEPT
 END;
 BEGIN
  INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
   VALUES(core_,'service_actor','scrub',statement_timestamp(),core_,'{}');
  RAISE EXCEPTION 'service actor entered parked shape';
 EXCEPTION WHEN SQLSTATE 'AKE05' THEN RAISE NOTICE 'ok parking_nonparkable_shape_refused'; END;
 PERFORM set_config('app.actor',COALESCE(executor_,''),true),set_config('app.requester',COALESCE(requester_,''),true);
END $$;

ROLLBACK;




BEGIN;
-- Each Matrix verdict has its own guard statement; structural link checks share its fixture.
CREATE TEMP TABLE seed_guard_matrix(a uuid,b uuid,t uuid,f uuid,loc uuid,p uuid,fb uuid) ON COMMIT DROP;
DO $$
DECLARE u jsonb; v jsonb; a uuid; b uuid; s uuid; t uuid; f uuid; loc uuid; sb uuid; p uuid; fb uuid; f_b uuid;
BEGIN
  u:=create_user_graph('mx-upload','mx-upload@x','MX','Upload','MX Upload'); a:=(u->>'user_id')::uuid;
  v:=create_user_graph('mx-other','mx-other@x','MX','Other','MX Other'); b:=(v->>'user_id')::uuid;
  PERFORM set_config('app.requester',(a)::text,true); PERFORM set_write_actor(a);   s:=create_space_graph(platform_id(),'mx-room','MX Room','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(u->>'account_id')::uuid,a); -- switches and parent rights policy are space facts
  t:=create_entity_with_profile('room',s,NULL,'Original room',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO room(id,kind) VALUES(t,'comments'); -- required creator
  INSERT INTO blob(content_hash,name,size,committed) VALUES(decode(repeat('af',32),'hex'),gen_random_uuid()::text,1,true);
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
    VALUES(a,decode(repeat('af',32),'hex'),'image/png',1,'media.png',a,jsonb_build_object('format',lower('image/png'),'format_version',1)) RETURNING id INTO f;
  INSERT INTO link(owner_entity_id,role,uri,file_id,created_by) VALUES(a,public.link_protocol_role('mxc'),'mxc://core/matrix-guard',f,a) RETURNING id INTO loc;
  sb:=create_space_graph(platform_id(),'mx-import','MX Import','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(v->>'account_id')::uuid,b); -- switches and parent rights policy are space facts
  p:=create_entity_with_profile('post',sb,NULL,'Own import source',NULL,NULL,b); INSERT INTO post(id,content_kind) VALUES(p,'text');
  INSERT INTO blob(content_hash,name,size,committed) VALUES(decode(repeat('bf',32),'hex'),gen_random_uuid()::text,1,true);
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata) VALUES(sb,decode(repeat('bf',32),'hex'),'image/png',1,'own.png',a,jsonb_build_object('format',lower('image/png'),'format_version',1)) RETURNING id INTO fb;
  -- A dedup winner belonging to someone else is never reassigned to the uploader.
  INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256('matrix-foreign-creator'::bytea),gen_random_uuid()::text,1,true);
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
    VALUES(a,sha256('matrix-foreign-creator'::bytea),'image/png',1,'foreign.png',b,jsonb_build_object('format',lower('image/png'),'format_version',1)) RETURNING id INTO f_b;
  INSERT INTO link(owner_entity_id,role,uri,file_id,created_by)
    VALUES(a,public.link_protocol_role('mxc'),'mxc://core/matrix-foreign-creator',f_b,a);
  INSERT INTO seed_guard_matrix VALUES(a,b,t,f,loc,p,fb);
END $$;
DO $$
DECLARE a uuid; b uuid; t uuid; f uuid; loc uuid; p uuid; fb uuid; f_b uuid; bad_uri text;
BEGIN
  SELECT * INTO STRICT a,b,t,f,loc,p,fb FROM seed_guard_matrix;
  BEGIN INSERT INTO link(owner_entity_id,role,uri,file_id) VALUES(a,public.link_protocol_role('reference'),'https://example.test/foreign',fb);
    RAISE EXCEPTION 'foreign-bucket reference link accepted';
  EXCEPTION WHEN SQLSTATE 'AKF01' THEN RAISE NOTICE 'ok link_foreign_bucket_file_rejected'; END;
  BEGIN INSERT INTO link(owner_entity_id,role,uri,file_id) VALUES(p,public.link_protocol_role('reference'),'https://example.test/staged',f);
    RAISE EXCEPTION 'staged MXC file exposed through foreign-bucket link';
  EXCEPTION WHEN SQLSTATE 'AKF01' THEN RAISE NOTICE 'ok link_staged_mxc_foreign_bucket_rejected'; END;
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
    VALUES(b,decode(repeat('af',32),'hex'),'image/png',1,'other.png',b,jsonb_build_object('format',lower('image/png'),'format_version',1)) RETURNING id INTO f_b;
  BEGIN
    INSERT INTO link(owner_entity_id,role,uri,file_id) VALUES(b,public.link_protocol_role('mxc'),'mxc://core/matrix-guard',f_b);
    RAISE EXCEPTION 'duplicate MXC accepted';
  EXCEPTION WHEN unique_violation THEN NULL; END;
  RAISE NOTICE 'ok matrix_mxc_unique';
  BEGIN
    INSERT INTO link(owner_entity_id,role,uri) VALUES(a,uuidv7(),'https://example.test');
    RAISE EXCEPTION 'unknown link role accepted';
  EXCEPTION WHEN SQLSTATE 'AKF03' THEN NULL; END;
  RAISE NOTICE 'ok matrix_unknown_link_role';
  BEGIN UPDATE link SET role=uuidv7() WHERE id=loc; RAISE EXCEPTION 'unknown updated link role accepted';
  EXCEPTION WHEN SQLSTATE 'AKF03' THEN RAISE NOTICE 'ok matrix_unknown_link_role_update'; END;
  FOREACH bad_uri IN ARRAY ARRAY['mxc://core/path/extra',E'mxc://core/path\n'] LOOP
    BEGIN UPDATE link SET uri=bad_uri WHERE id=loc; RAISE EXCEPTION 'malformed MXC accepted';
    EXCEPTION WHEN check_violation THEN NULL; END;
  END LOOP;
  RAISE NOTICE 'ok matrix_mxc_uri_segments_and_whitespace';

  BEGIN
    INSERT INTO link(owner_entity_id,role,uri) VALUES(a,public.link_protocol_role('mxc'),'mxc://core/no-file');
    RAISE EXCEPTION 'MXC without file accepted';
  EXCEPTION WHEN check_violation THEN NULL; END;
  BEGIN
    INSERT INTO link(owner_entity_id,role,uri,file_id) VALUES(a,public.link_protocol_role('mxc'),'https://core/wrong',f);
    RAISE EXCEPTION 'non-MXC URI accepted';
  EXCEPTION WHEN check_violation THEN NULL; END;
  RAISE NOTICE 'ok matrix_mxc_structural_shape';
END $$;
DO $$
DECLARE a uuid; f uuid;
BEGIN
  SELECT q.a,q.f INTO STRICT a,f FROM seed_guard_matrix q;
  IF (SELECT owner_entity_id FROM file WHERE id=f) IS NOT NULL OR NOT (SELECT can_read FROM matrix_media_access(a,'mxc://core/matrix-guard'))
 THEN
    RAISE EXCEPTION 'MXC location granted staging access or hid creator'; END IF;
  RAISE NOTICE 'ok matrix_location_staging_creator_only';
END $$;
DO $$
DECLARE a uuid; f uuid;
BEGIN
  SELECT q.a,q.f INTO STRICT a,f FROM seed_guard_matrix q;
  UPDATE file SET created_at=now()-interval '2 days',touched_at=now()-interval '2 days' WHERE id=f;
  -- the grace ends staging, not the creator's own read.
  IF (SELECT can_read FROM matrix_media_access(a,'mxc://core/matrix-guard')) IS DISTINCT FROM true THEN
    RAISE EXCEPTION 'creator lost their staged MXC after the grace'; END IF;
  UPDATE file SET created_at=now(),touched_at=now() WHERE id=f;
  RAISE NOTICE 'ok matrix_staging_creator_reads_after_grace';
END $$;
DO $$
DECLARE a uuid; b uuid; loc uuid; tmp_owner uuid;
BEGIN
  SELECT q.a,q.b,q.loc INTO STRICT a,b,loc FROM seed_guard_matrix q;
  tmp_owner:=create_entity_with_profile('document',a,NULL,'Staging mismatch',NULL,NULL,a,'richtext');
  INSERT INTO document(id,doc_type) VALUES(tmp_owner,'richtext');
  -- the factory gives documents their own bucket. The staging mismatch fixture needs the same bucket.
  DELETE FROM storage_bucket WHERE entity_id=tmp_owner;
  UPDATE link SET owner_entity_id=tmp_owner WHERE id=loc;
  PERFORM set_config('app.requester',b::text,true),set_config('app.actor',b::text,true);
  IF (SELECT can_read FROM matrix_media_access(b,'mxc://core/matrix-guard')) IS DISTINCT FROM false THEN
    RAISE EXCEPTION 'foreign staging owner readable'; END IF;
  PERFORM set_config('app.requester',a::text,true),set_config('app.actor',a::text,true);
  UPDATE link SET owner_entity_id=a WHERE id=loc;

  RAISE NOTICE 'ok matrix_staging_owner_must_match_uploader';
END $$;
DO $$
DECLARE a uuid;
BEGIN
  SELECT q.a INTO STRICT a FROM seed_guard_matrix q;
  IF (SELECT can_read FROM matrix_media_access(a,'mxc://core/matrix-foreign-creator')) THEN
    RAISE EXCEPTION 'foreign creator dedup granted upload preview'; END IF;
  RAISE NOTICE 'ok matrix_foreign_creator_dedup_denied';
END $$;
DO $$
DECLARE a uuid; room_ uuid; file_ uuid; locator_ uuid; media_ uuid; first_ uuid; second_ uuid;
BEGIN
  SELECT q.a,q.t INTO STRICT a,room_ FROM seed_guard_matrix q;
  INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256('message-media-fk'::bytea),gen_random_uuid()::text,1,true);
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
    VALUES(entity_bucket(room_),sha256('message-media-fk'::bytea),'image/png',1,'media.png',a,
      '{"format":"image/png","format_version":1}') RETURNING id INTO file_;
  INSERT INTO link(owner_entity_id,role,uri,file_id,created_by)
    VALUES(room_,public.link_protocol_role('mxc'),'mxc://core/media-fk',file_,a) RETURNING id INTO locator_;
  SELECT id INTO STRICT media_ FROM attribute_type WHERE namespace='native' AND name='media' AND kind='message';
  BEGIN
    INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,media_file_id,payload)
      VALUES(room_,1,media_,a,file_,'{}');
    RAISE EXCEPTION 'message media without a locator was admitted';
  EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok message_media_columns_paired'; END;
  INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,media_file_id,media_locator_id,payload)
    VALUES(room_,1,media_,a,file_,locator_,'{}') RETURNING id INTO first_;
  INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,media_file_id,media_locator_id,payload)
    VALUES(room_,2,media_,a,file_,locator_,'{}') RETURNING id INTO second_;
  BEGIN
    UPDATE message SET media_file_id=uuidv7() WHERE id=second_;
    RAISE EXCEPTION 'message media referenced an unknown file';
  EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok message_media_file_exists'; END;
  UPDATE message SET media_file_id=NULL,media_locator_id=NULL WHERE id=first_;
  BEGIN
    DELETE FROM link WHERE id=locator_;
    RAISE EXCEPTION 'locator was deleted while an occurrence existed';
  EXCEPTION WHEN restrict_violation THEN RAISE NOTICE 'ok message_media_locator_last_occurrence'; END;
  UPDATE message SET media_file_id=NULL,media_locator_id=NULL WHERE id=second_;
  DELETE FROM link WHERE id=locator_;
  IF (SELECT count(*) FROM message WHERE id IN (first_,second_) AND media_file_id IS NULL AND media_locator_id IS NULL)<>2 THEN
    RAISE EXCEPTION 'retiring media removed a message'; END IF;
  RAISE NOTICE 'ok message_events_survive_media_retirement';
END $$;
-- A Matrix avatar uses the current profile slot and the owner's live verdict.
DO $$ DECLARE a uuid; b uuid; room_ uuid; actor_file_ uuid; room_file_ uuid;
 room_loc_ uuid:=uuidv7(); actor_loc_ uuid:=uuidv7();
 room_uri_ text:='mxc://core/'||room_loc_; actor_uri_ text:='mxc://core/'||actor_loc_;
BEGIN
 SELECT q.a,q.b,q.t,q.f INTO STRICT a,b,room_,actor_file_ FROM seed_guard_matrix q;
 SELECT id INTO STRICT room_file_ FROM file WHERE bucket_id=entity_bucket(room_)
  AND content_hash=sha256('message-media-fk'::bytea);
 UPDATE profile SET avatar_file_id=room_file_ WHERE entity_id=room_;
 UPDATE profile SET avatar_file_id=actor_file_ WHERE entity_id=a;
 UPDATE file SET owner_entity_id=CASE id WHEN room_file_ THEN room_ ELSE a END WHERE id IN (room_file_,actor_file_);
 INSERT INTO link(id,owner_entity_id,role,uri,file_id)
 VALUES (room_loc_,room_,public.link_protocol_role('mxc_avatar'),room_uri_,room_file_),
        (actor_loc_,a,public.link_protocol_role('mxc_avatar'),actor_uri_,actor_file_);
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 IF (SELECT can_read FROM matrix_media_access(a,room_uri_)) IS DISTINCT FROM true
  OR (SELECT can_read FROM matrix_media_access(a,actor_uri_)) IS DISTINCT FROM true THEN
  RAISE EXCEPTION 'room reader or actor lost the current Matrix avatar'; END IF;
 PERFORM set_config('app.requester',b::text,true); PERFORM set_config('app.actor',b::text,true);
 IF (SELECT can_read FROM matrix_media_access(b,room_uri_)) IS DISTINCT FROM false THEN
  RAISE EXCEPTION 'non-reader obtained the room avatar'; END IF;
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 UPDATE profile SET avatar_file_id=NULL WHERE entity_id=room_;
 UPDATE file SET created_by=NULL WHERE id=room_file_; -- a room reader, not the creator
 IF (SELECT can_read FROM matrix_media_access(a,room_uri_)) IS DISTINCT FROM false THEN
  RAISE EXCEPTION 'room reader obtained an obsolete avatar'; END IF;
 RAISE NOTICE 'ok matrix_avatar_requires_current_slot_and_reader';
END $$;
ROLLBACK;







-- Check that message budgets count declared message kinds.

BEGIN;
DO $$
DECLARE cfg jsonb;
BEGIN
 SELECT options INTO cfg FROM entity_type_config WHERE entity_type='platform';
 IF EXISTS(SELECT 1 FROM jsonb_each(cfg->'message_budgets') b
   WHERE jsonb_array_length(b.value->'counts_with')=0 OR EXISTS(
    SELECT 1 FROM jsonb_array_elements_text(b.value->'counts_with') k
    WHERE NOT cfg->'message_kinds' ? k OR (b.value#>>'{window,kind}'='fixed_epoch' AND cfg#>>ARRAY['message_kinds',k,'unit'] IS DISTINCT FROM b.value->>'unit')))
 THEN RAISE EXCEPTION 'budget has no declared counting kind'; END IF;
 RAISE NOTICE 'ok message_budget_counting_kinds_resolve';
 IF cfg#>'{message_budgets,invitation-resend-interval}' IS DISTINCT FROM
 '{"scope":"recipient","window":{"kind":"min_interval","seconds":300,"sentinel":"1970-01-01T00:00:00Z"},"unit":"requests","counts_with":["invitation.email.resend"],"limit":1,"exempt_roles":[]}'::jsonb
 THEN RAISE EXCEPTION 'resend interval declaration differs from legacy'; END IF;
 RAISE NOTICE 'ok message_budget_resend_interval_declaration';
END $$;
ROLLBACK;



-- An invitation delivery uses its retained source to resolve an address at dispatch.
BEGIN;
DO $$
BEGIN
 INSERT INTO notification_delivery(outbox_id,purpose,destination_selector,channel)
 VALUES (900003,'email_invitation','invitation','email');
 IF (SELECT destination_key FROM notification_delivery WHERE outbox_id=900003)
   IS DISTINCT FROM 'invitation' THEN RAISE EXCEPTION 'invitation delivery has the wrong destination key'; END IF;
 BEGIN
  INSERT INTO notification_delivery(outbox_id,purpose,destination_selector,channel)
  VALUES (900004,'email_invitation','invitation','push');
  RAISE EXCEPTION 'invitation delivery admitted a non-email channel';
 EXCEPTION WHEN check_violation THEN NULL; END;
 BEGIN
  INSERT INTO notification_delivery(outbox_id,purpose,destination_selector,recipient_id,channel)
  VALUES (900005,'email_invitation','invitation',uuidv7(),'email');
  RAISE EXCEPTION 'invitation delivery admitted an actor target';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok notification_invitation_destination_is_email_only';
END $$;
ROLLBACK;

BEGIN;
-- notification_materialization and notification_candidate_chunk are gone; the outbox-intake worker
-- writes inbox and delivery rows in one transaction. The materialization, chunk, freeze and frozen-recipient checks left
-- with those tables; the declarations and structural delivery checks stay.
DO $$
DECLARE u uuid; d jsonb;
BEGIN
 u:=(create_user_graph('notification-freeze','notification-freeze@test.invalid','Freeze','One','Freeze One')->>'user_id')::uuid;
 PERFORM set_config('app.requester',(u)::text,true); PERFORM set_write_actor(u);
 d:=jsonb_build_object('refs',jsonb_build_object('actors',jsonb_build_array(u::text)),'actor_facts','{}'::jsonb,'content','private rendered copy');
 INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,destination,payload)
  VALUES(900002,'organization_message',u,'actor','inapp','{}',d),
        (900002,'organization_message',u,'actor','email','{"address":"freeze@test.invalid"}',d),
        (900002,'organization_message_sender',u,'actor','inapp','{}',d);
 INSERT INTO notification(id,recipient_id,outbox_id,type_id,created_at) VALUES(uuidv7(),u,900002,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name='organization_message'),now()),(uuidv7(),u,900002,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name='organization_message_sender'),now());
 IF (SELECT count(*) FROM notification WHERE outbox_id=900002)<>2 THEN RAISE EXCEPTION 'purpose identity collapsed'; END IF;
 BEGIN
  INSERT INTO notification(id,recipient_id,outbox_id,type_id,created_at) VALUES(uuidv7(),u,900002,(SELECT id FROM attribute_type WHERE namespace='core' AND kind='notification' AND name='organization_message'),now());
  RAISE EXCEPTION 'same purpose duplicated';
 EXCEPTION WHEN unique_violation THEN RAISE NOTICE 'ok notification_inbox_identity_includes_purpose'; END;
 INSERT INTO notification_delivery(outbox_id,purpose,destination_selector,channel,destination,payload)
  VALUES(900001,'organization_invited_to_space','platform_support','email','{"address":"support@test.invalid"}',d);
 INSERT INTO outbox(kind,aggregate_id,payload) VALUES('test.notification-intake.v1',u,'{}');
 PERFORM assert_ok('notification_intake_starts_incomplete',
  (SELECT NOT notification_intake_complete FROM outbox WHERE kind='test.notification-intake.v1'));
 INSERT INTO push_subscription(user_id,transport_id,endpoint)
 SELECT u,id,'test-native-'||name FROM attribute_type
 WHERE namespace='push' AND name IN ('transport.fcm','transport.apns');
 PERFORM assert_ok('native_push_subscriptions_need_no_keys',
  (SELECT count(*)=2 FROM push_subscription WHERE user_id=u AND keys IS NULL));
 UPDATE notification_delivery SET state='dead_letter',outcome='expired' WHERE outbox_id=900002 AND channel='inapp';
 BEGIN
  UPDATE notification_delivery SET outcome='exhausted' WHERE outbox_id=900002 AND channel='inapp';
  RAISE EXCEPTION 'unattempted delivery marked exhausted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 BEGIN
  UPDATE notification_delivery SET outcome=NULL WHERE outbox_id=900002 AND channel='inapp';
  RAISE EXCEPTION 'dead letter admitted without an outcome';
 EXCEPTION WHEN check_violation THEN NULL; END;
 BEGIN
  UPDATE notification_delivery SET state='sent_unknown' WHERE outbox_id=900002 AND channel='inapp';
  RAISE EXCEPTION 'unattempted delivery marked sent_unknown';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok notification_delivery_expiry_and_attempt_outcomes';
 UPDATE notification_delivery SET attempts=1 WHERE outbox_id=900002 AND channel='email';
 UPDATE notification_delivery SET state='sent_unknown' WHERE outbox_id=900002 AND channel='email';
 UPDATE notification_delivery SET state='sending',attempts=2 WHERE outbox_id=900002 AND channel='email';
 UPDATE notification_delivery SET attempts=3 WHERE outbox_id=900002 AND channel='email';
 UPDATE notification_delivery SET attempts=4 WHERE outbox_id=900002 AND channel='email';
 UPDATE notification_delivery SET attempts=5 WHERE outbox_id=900002 AND channel='email';
 UPDATE notification_delivery SET state='dead_letter',outcome='exhausted' WHERE outbox_id=900002 AND channel='email';
 BEGIN UPDATE notification_delivery SET state='sending',attempts=6 WHERE outbox_id=900002 AND channel='email';
  RAISE EXCEPTION 'sixth delivery attempt admitted';
 EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok notification_delivery_five_attempts'; END;
END $$;
ROLLBACK;


BEGIN;
DO $$
DECLARE actual bytea; expected text;
BEGIN
  expected:='{"a":[true,false,null,1,0,0.00001,100000000000000000000],"z":"é東京","é":2}';
  actual:=template_body_bytes('{"é":2.0,"z":"é東京","a":[true,false,null,1e0,-0.0,1e-5,1e20]}'::jsonb);
  IF actual<>convert_to(expected,'UTF8') THEN RAISE EXCEPTION 'canonical byte vector mismatch: %',convert_from(actual,'UTF8'); END IF;
  IF convert_from(template_body_bytes(to_jsonb(chr(1)||chr(8)||chr(9)||chr(10)||chr(12)||chr(13)||chr(31)||chr(34)||chr(92)||'/')),'UTF8')
    <> E'"\\u0001\\b\\t\\n\\f\\r\\u001f\\"\\\\/"' THEN RAISE EXCEPTION 'control escaping mismatch'; END IF;
  IF template_body_bytes(to_jsonb(U&'e\0301'::text))=template_body_bytes(to_jsonb('é'::text)) THEN RAISE EXCEPTION 'unexpected unicode normalization'; END IF;
  RAISE NOTICE 'ok template_body_canonical_byte_vectors';
END $$;
DO $$ DECLARE descriptor_ jsonb; BEGIN
  descriptor_:=jsonb_build_object('kind','guidelines','body',jsonb_build_object('type','core.guidelines','value','Body'),'assets','{}'::jsonb);
  IF template_body_hash(descriptor_)<>encode(sha256(convert_to(E'alkemio-template-body-v1\n{"assets":{},"body":{"type":"core.guidelines","value":"Body"},"kind":"guidelines"}','UTF8')),'hex') THEN
    RAISE EXCEPTION 'hash prefix or serialization changed'; END IF;
  RAISE NOTICE 'ok template_body_domain_separation_vector';
END $$;
ROLLBACK;



BEGIN;
DO $$
DECLARE actual jsonb;
BEGIN
 SELECT jsonb_object_agg(entity_type,options->'handle_rename_requires') INTO actual
 FROM entity_type_config WHERE entity_type IN ('user','virtual_contributor','organization','service_actor');
 IF actual IS DISTINCT FROM '{"user":["UPDATE_NAMEID"],"virtual_contributor":["UPDATE_NAMEID"],"organization":["UPDATE_NAMEID"],"service_actor":null}'::jsonb
 THEN RAISE EXCEPTION 'actor handle rename declaration widened or omitted'; END IF;
 RAISE NOTICE 'ok actor_handle_rename_legacy_gate_set';
END $$;
ROLLBACK;

BEGIN;
DO $$
DECLARE cfg jsonb; room jsonb;
BEGIN
 SELECT value_schema#>'{properties,video_call_room_id}' INTO room FROM attribute_type
 WHERE namespace='core' AND name='space_settings';
 IF room IS DISTINCT FROM '{"type":"string","format":"uuid","readOnly":true,"clone":false}'::jsonb
 THEN RAISE EXCEPTION 'video-call room identity must be managed, UUID and non-cloning'; END IF;
 RAISE NOTICE 'ok video_call_room_identity_managed';
 IF NOT EXISTS(SELECT 1 FROM attribute_type t CROSS JOIN LATERAL blueprint_reference_paths(t.options->'reference_paths') p
 WHERE t.namespace='core' AND t.name='space_settings' AND p.keys=ARRAY['video_call_room_id'] AND p.kind='id') THEN
 RAISE EXCEPTION 'video-call room UUID missing portable identity classification'; END IF;
 SELECT options->'reference_paths' INTO cfg FROM attribute_type WHERE namespace='core' AND name='space_settings';
 IF blueprint_portable_value('{"video_call_room_id":"00000000-0000-0000-0000-000000000123","permissions":{"members_video_call":true}}',cfg)
 IS DISTINCT FROM '{"permissions":{"members_video_call":true}}'::jsonb THEN
 RAISE EXCEPTION 'video-call export must strip only the room identity'; END IF;
 BEGIN
 PERFORM blueprint_portable_value('{"video_call_room_id":"00000000-0000-0000-0000-000000000123"}',cfg,true);
 RAISE EXCEPTION 'video-call import accepted a populated room identity';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 RAISE NOTICE 'ok video_call_room_identity_stripped_on_export_rejected_on_import';
END $$;
ROLLBACK;
BEGIN;

-- A space has no kind; kind leaves the meta filters and fields.

-- The words live in reserved_handle; the all-scope rows exempt posts (db/seed/platform/reserved_handle.tsv:150-165)
SELECT assert_ok('reserved_subviews_all_depths',EXISTS(SELECT FROM reserved_handle WHERE scope::text='all') AND NOT EXISTS(
 SELECT 1 FROM reserved_handle r WHERE r.scope::text='all'
   AND (handle_allowed('space',uuidv7(),r.handle,'space') OR handle_allowed('user',platform_id(),r.handle))));
SELECT assert_ok('identity_routes_root_only',NOT handle_allowed('user',platform_id(),'recovery')
 AND handle_allowed('post',uuidv7(),'recovery','space') AND handle_allowed('post',uuidv7(),'success','space') AND NOT handle_allowed('post',uuidv7(),'sign_up','space'));
-- 16 optional public links are added; the required set is unchanged.
ROLLBACK;

BEGIN;
DO $$
DECLARE g jsonb; a uuid; b uuid; s uuid; t uuid; p uuid; q uuid; f uuid; f2 uuid; f3 uuid;
 k uuid; v uuid; vv uuid; role_ text; scopes_ jsonb; buckets_ jsonb;
BEGIN
 g:=create_user_graph('mirror-fix-a','mirror-fix-a@x','Mirror','A','Mirror A'); a:=(g->>'user_id')::uuid;
 s:=create_space_graph(platform_id(),'mirror-fix-source','Mirror source','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,a); -- switches and parent rights policy are space facts
 t:=create_space_graph(platform_id(),'mirror-fix-target','Mirror target','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,a); -- switches and parent rights policy are space facts
 g:=create_user_graph('mirror-fix-b','mirror-fix-b@x','Mirror','B','Mirror B'); b:=(g->>'user_id')::uuid;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(b,s,'member');
 p:=create_entity_with_profile('post',s,NULL,'Public source',NULL,NULL,a); INSERT INTO post(id,content_kind) VALUES(p,'text');
 q:=create_entity_with_profile('post',s,NULL,'Private destination',NULL,NULL,a); INSERT INTO post(id,content_kind) VALUES(q,'text');
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::public.authz_scalar WHERE entity_id=q AND fact_id='draft_filter'; -- post status is the draft_filter fact
 SELECT id INTO k FROM attribute_type WHERE namespace='core' AND name='stage';
 INSERT INTO choice_set(attribute_type_id,owner_entity_id) VALUES(k,p) RETURNING id INTO v;
 BEGIN UPDATE choice_set SET owner_entity_id=NULL WHERE id=v; RAISE EXCEPTION 'ownerless stage accepted';
 EXCEPTION WHEN SQLSTATE 'AKV03' THEN RAISE NOTICE 'ok mirror_ownerless_canonical_choice_set_rejected'; END;
END $$;

SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
ROLLBACK;

-- Legacy hosting visibility is root-only; catalog management remains.
BEGIN;
CREATE TEMP TABLE ha_actor(label text PRIMARY KEY,id uuid,account uuid);
CREATE TEMP TABLE ha_target(label text PRIMARY KEY,id uuid);
DO $$ DECLARE n text; k text; j jsonb; o uuid; acc uuid; s uuid; sub uuid; p uuid; d uuid; t uuid; a uuid;
BEGIN
 FOREACH n IN ARRAY ARRAY['host','account-admin','org-owner','org-admin','org-associate','outsider','cfa','resource-admin','support','users-admin','license-manager'] LOOP
  j:=create_user_graph('ha-'||n,'ha-'||n||'@example.test','Hosting',n,n);
  INSERT INTO ha_actor VALUES(n,(j->>'user_id')::uuid,(j->>'account_id')::uuid);
 END LOOP;
 SELECT account INTO acc FROM ha_actor WHERE label='host';
 INSERT INTO credential(actor_id,resource_id,role) SELECT id,acc,'admin' FROM ha_actor WHERE label='account-admin';
 o:=create_entity_with_profile('organization',platform_id(),'ha-org','Hosting organization',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO organization(id) VALUES(o);
 INSERT INTO entity(entity_type,parent_id,created_by) VALUES('account',o,o) RETURNING id INTO acc; -- required creator
 INSERT INTO account(id) VALUES(acc); PERFORM assign_account_base_plans(acc);
 INSERT INTO credential(actor_id,resource_id,role) VALUES(o,acc,'owner');
 INSERT INTO credential(actor_id,resource_id,role) SELECT id,o,'associate' FROM ha_actor WHERE label LIKE 'org-%';
 INSERT INTO credential(actor_id,resource_id,role) SELECT id,o,CASE label WHEN 'org-admin' THEN 'admin'::public.authz_relation ELSE 'owner'::public.authz_relation END FROM ha_actor WHERE label IN ('org-admin','org-owner');
 INSERT INTO ha_target VALUES('organization',o),('org-account',acc);
 INSERT INTO credential(actor_id,resource_id,role) SELECT a.id,platform_id(),r.role FROM ha_actor a JOIN (VALUES ('cfa','content-full-access'::public.authz_relation),('resource-admin','resource-admin'),('support','support'),('users-admin','users-admin'),('license-manager','license-manager')) r(label,role) USING(label);
 FOR n,acc IN SELECT 'user',account FROM ha_actor WHERE label='host' UNION ALL SELECT 'org',id FROM ha_target WHERE label='org-account' LOOP
  IF n='user' THEN INSERT INTO ha_target VALUES('user-account',acc); END IF;
  s:=create_space_graph(platform_id(),NULL,n||' private space','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',acc,platform_id()); INSERT INTO ha_target VALUES(n||'-space',s); -- switches and parent rights policy are space facts
  sub:=create_space_graph(s,NULL,n||' subspace','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); INSERT INTO ha_target VALUES(n||'-subspace',sub); -- switches and parent rights policy are space facts
  p:=create_entity_with_profile('post',sub,NULL,n||' post',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(p,'text'); INSERT INTO ha_target VALUES(n||'-post',p); -- required creator
  d:=create_entity_with_profile('document',p,NULL,n||' document',NULL,NULL,'00000000-0000-0000-0000-00000000000b','richtext'); INSERT INTO document(id,doc_type) VALUES(d,'richtext'); INSERT INTO ha_target VALUES(n||'-document',d); -- required creator
  p:=create_entity_with_profile('post',sub,NULL,n||' board',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind,response_kind) VALUES(p,'text','task'); INSERT INTO ha_target VALUES(n||'-board',p); -- required creator
  t:=create_entity_with_profile('room',sub,NULL,n||' room',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO room(id,kind) VALUES(t,'comments'); INSERT INTO ha_target VALUES(n||'-room',t); -- required creator
  -- packs, hubs and knowledge bases are entity types; packs and hubs are parented on the account
  s:=create_entity_with_profile('innovation_pack',acc,NULL,n||' pack',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO innovation_pack(id) VALUES(s); INSERT INTO ha_target VALUES(n||'-pack',s);
  t:=create_entity_with_profile('template',s,NULL,n||' template',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO template(id,kind) VALUES(t,'guidelines'); INSERT INTO ha_target VALUES(n||'-template',t); -- required creator
  s:=create_entity_with_profile('innovation_hub',acc,NULL,n||' hub',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO innovation_hub(id,subdomain) VALUES(s,n||'-hosting-hub'); INSERT INTO ha_target VALUES(n||'-homepage',s);
  t:=create_entity_with_profile('virtual_contributor',acc,NULL,n||' vc',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO agent(id,entity_type,kind,status) VALUES(t,'virtual_contributor','vc','ready'); -- no search_visibility (who_may_read fact) INSERT INTO ha_target VALUES(n||'-vc',t); -- required creator
  s:=create_entity_with_profile('knowledge_base',t,NULL,n||' knowledge base',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO ha_target VALUES(n||'-knowledge_base',s);
  p:=create_entity_with_profile('post',s,NULL,n||' knowledge post',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(p,'text'); INSERT INTO ha_target VALUES(n||'-knowledge_base-post',p); -- required creator
 END LOOP;
 INSERT INTO ha_target VALUES('forum','00000000-0000-0000-0000-000000000005'); -- the seeded forum
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
END $$;

-- Knowledge bases and the forum are entity types with no space row
SELECT assert_ok('hosting_canonical_knowledge_and_forum_fixtures',
 (SELECT count(*)=2 FROM ha_target t JOIN entity e ON e.id=t.id JOIN entity p ON p.id=e.parent_id
  WHERE t.label IN ('user-knowledge_base','org-knowledge_base') AND e.entity_type='knowledge_base' AND p.entity_type='virtual_contributor'
   AND NOT EXISTS(SELECT FROM space s WHERE s.id=e.id))
 AND (SELECT count(*)=1 FROM ha_target t JOIN entity e ON e.id=t.id
  WHERE t.label='forum' AND e.entity_type='forum' AND e.parent_id=platform_id())
 AND (SELECT count(*)=2 FROM ha_target WHERE label IN ('user-space','org-space')));
-- A space has no kind; hosting_grants keeps the one key space

-- Organization graph factory: constraint checks are forced at the commit boundary.
SAVEPOINT organization_factory_probe;
SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent DEFERRED;
DO $$ DECLARE caller uuid; g jsonb; o uuid; a uuid; before_count bigint;
BEGIN
 caller:=(create_user_graph('org-factory-owner','org-factory-owner@test.invalid','Factory','Owner','Factory owner')->>'user_id')::uuid;
 g:=create_organization('org-factory','Factory organization','Tagline','Description','Legal name','example.test','https://example.test','contact@example.test',caller);
 o:=(g->>'organization_id')::uuid; a:=(g->>'account_id')::uuid;
 IF (EXISTS(SELECT 1 FROM organization x JOIN entity e ON e.id=x.id JOIN profile p ON p.entity_id=x.id WHERE x.id=o AND e.parent_id=platform_id() AND e.created_by=caller AND e.handle='org-factory' AND x.legal_name='Legal name' AND x.domain='example.test' AND x.website='https://example.test' AND x.contact_email='contact@example.test' AND p.display_name='Factory organization' AND p.tagline='Tagline' AND p.description='Description') AND EXISTS(SELECT 1 FROM account x JOIN entity e ON e.id=x.id WHERE x.id=a AND e.parent_id=o AND e.created_by=caller)) IS NOT TRUE THEN RAISE EXCEPTION 'organization_factory_graph'; END IF;
 RAISE NOTICE 'ok organization_factory_graph';
 IF ((SELECT count(*)=2 AND bool_and(max_file_size=15728640) FROM storage_bucket WHERE entity_id IN(o,a))) IS NOT TRUE THEN RAISE EXCEPTION 'organization_factory_buckets'; END IF;
 RAISE NOTICE 'ok organization_factory_buckets';
 IF (EXISTS(SELECT 1 FROM plan_assignment pa JOIN license_plan lp ON lp.id=pa.plan_id WHERE pa.target_entity_id=a AND lp.enabled AND lp.scope='account' AND lp.auto_assign_to @> ARRAY['organization']::public.authz_entity_type[] AND pa.expires_at IS NULL)) IS NOT TRUE THEN RAISE EXCEPTION 'organization_factory_base_plans'; END IF;
 RAISE NOTICE 'ok organization_factory_base_plans';
 IF (EXISTS(SELECT 1 FROM credential WHERE actor_id=caller AND resource_id=o AND role::public.authz_relation='associate' AND expires_at IS NULL) AND EXISTS(SELECT 1 FROM credential WHERE actor_id=caller AND resource_id=o AND role::public.authz_relation='admin' AND expires_at IS NULL) AND NOT EXISTS(SELECT 1 FROM credential WHERE resource_id=o AND role::public.authz_relation='owner') AND EXISTS(SELECT 1 FROM credential WHERE actor_id=o AND resource_id=a AND role::public.authz_relation='owner' AND expires_at IS NULL)) IS NOT TRUE THEN RAISE EXCEPTION 'organization_factory_owners'; END IF;
 RAISE NOTICE 'ok organization_factory_owners';
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent DEFERRED;
 RAISE NOTICE 'ok organization_factory_commit_constraints';
 SELECT count(*) INTO before_count FROM entity;
 BEGIN
  PERFORM create_organization('org-no-creator','Missing creator');
  RAISE EXCEPTION 'missing creator accepted';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 IF ((SELECT count(*)=before_count FROM entity)) IS NOT TRUE THEN RAISE EXCEPTION 'organization_factory_creator_required'; END IF;
 RAISE NOTICE 'ok organization_factory_creator_required';
 BEGIN
  UPDATE license_plan SET auto_assign_to='{}' WHERE scope='account';
  PERFORM create_organization('org-no-base','Missing base',p_created_by=>caller);
  RAISE EXCEPTION 'missing base accepted';
 EXCEPTION WHEN SQLSTATE 'AKL01' THEN NULL; END;
 IF ((SELECT count(*)=before_count FROM entity)) IS NOT TRUE THEN RAISE EXCEPTION 'organization_factory_failure_atomic'; END IF;
 RAISE NOTICE 'ok organization_factory_failure_atomic';
 BEGIN
  PERFORM create_organization('org-factory','Duplicate handle',p_created_by=>caller);
  RAISE EXCEPTION 'duplicate handle accepted';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 IF ((SELECT count(*)=before_count FROM entity)) IS NOT TRUE THEN RAISE EXCEPTION 'organization_factory_handle_uniqueness'; END IF;
 RAISE NOTICE 'ok organization_factory_handle_uniqueness';
END $$;
ROLLBACK TO SAVEPOINT organization_factory_probe;
SAVEPOINT file_storage_contract;
DO $$ DECLARE h bytea:=decode(repeat('a1',32),'hex'); other_h bytea:=decode(repeat('b2',32),'hex');
BEGIN
 -- every target is an equal replica; no target carries a role.
 IF EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='public' AND table_name='storage_target' AND column_name='role') THEN RAISE EXCEPTION 'storage target role reappeared'; END IF;
 RAISE NOTICE 'ok storage_targets_equal_replicas_without_role';
 INSERT INTO storage_target(name,kind,endpoint) VALUES('key-a','fs','/fixture/a'),('key-b','fs','/fixture/b');
 INSERT INTO blob(content_hash,name,size) VALUES(h,'witness-name-a',1),(other_h,'witness-name-b',1);
 BEGIN
  INSERT INTO blob(content_hash,size) VALUES(decode(repeat('c4',32),'hex'),1);
  RAISE EXCEPTION 'missing blob name admitted';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 RAISE NOTICE 'ok blob_name_required';
 BEGIN
  INSERT INTO blob(content_hash,name,size) VALUES(decode(repeat('c4',32),'hex'),'',1);
  RAISE EXCEPTION 'empty blob name admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok blob_name_nonempty';
 BEGIN
  INSERT INTO blob(content_hash,name,size) VALUES(decode(repeat('c4',32),'hex'),'witness-name-a',1);
  RAISE EXCEPTION 'two content hashes claimed one blob name';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 RAISE NOTICE 'ok blob_name_unique';
 IF EXISTS(SELECT 1 FROM blob WHERE content_hash IN(h,other_h) AND name IN(encode(content_hash,'hex'),encode(sha256(content_hash),'hex'))) THEN RAISE EXCEPTION 'witness name derived from its content hash'; END IF;
 RAISE NOTICE 'ok blob_name_distinct_from_content_hash';
 INSERT INTO blob_replica(content_hash,target) VALUES(h,'key-a'),(h,'key-b');
END $$;
ROLLBACK TO SAVEPOINT file_storage_contract;
SET CONSTRAINTS ALL IMMEDIATE;
ROLLBACK;
BEGIN;
-- OIDC clients alkemio-web-matrix and synapse-client are not seeded: three clients, two consents.
-- Element Web v1.12.32 BasePlatform.getOAuthCallbackUrl adds this query parameter.

-- A stored fact keeps its declared value kind (and so does a type default: a local
-- row check on fact_type) and a reference role is a declared row; both
-- are foreign keys (fact_type value_kind from the fact-name vocabulary; entity_reference.role attribute rows).
DO $$ DECLARE g jsonb; s uuid;
BEGIN
 g:=create_user_graph(NULL,'seedfix1-kinds@x','Kinds','Witness','Kinds Witness');
 s:=create_space_graph(platform_id(),NULL,'Kinds witness','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,(g->>'user_id')::uuid);
 IF NOT EXISTS(SELECT 1 FROM entity_fact WHERE entity_id=s AND fact_id='promote' AND value_kind='boolean')
  OR NOT EXISTS(SELECT 1 FROM entity_reference WHERE owner_entity_id=s AND role='host') THEN
  RAISE EXCEPTION 'assertion failed: declared fact kind or reference role not admitted'; END IF;
 BEGIN
  UPDATE entity_fact SET value=ROW('string',NULL,NULL,'yes')::public.authz_scalar WHERE entity_id=s AND fact_id='promote';
  RAISE EXCEPTION 'assertion failed: a string value admitted for a boolean fact';
 EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok fact_value_kind_follows_declaration'; END;
 BEGIN
  INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES(s,platform_id(),'undeclared');
  RAISE EXCEPTION 'assertion failed: an undeclared reference role admitted';
 EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok reference_role_is_declared_row'; END;
 BEGIN
  UPDATE fact_type SET default_value=ROW('string',NULL,NULL,'yes')::public.authz_scalar WHERE fact_id='allow_guests' AND entity_type='space';
  RAISE EXCEPTION 'assertion failed: a string default admitted for a boolean fact';
 EXCEPTION WHEN check_violation THEN RAISE NOTICE 'ok fact_default_keeps_value_kind'; END;
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- A template's whiteboard receives no PUBLIC_SHARE, from the space admin (#332 stops at the
-- template library, inheritance #41; #87 GRANT with implication #45) or from its creator (#331): legacy authorizes template
-- content without space settings (template.service.authorization.ts:128-131), which the PUBLIC_SHARE rules need
-- (whiteboard.service.authorization.ts:170-198,334-341). A whiteboard under a live callout and a document in a room keep it
-- (content_terminal reaches the platform through spaces, posts, rooms and documents).
DO $$ DECLARE g jsonb; a uuid; c uuid; s uuid; t uuid; p uuid; r uuid; tw uuid; lw uuid; rd uuid; va jsonb; vc jsonb;
BEGIN
 g:=create_user_graph(NULL,'r2-authz-7a@x','Share','Admin','Share Admin'); a:=(g->>'user_id')::uuid;
 c:=(create_user_graph(NULL,'r2-authz-7a-creator@x','Share','Creator','Share Creator')->>'user_id')::uuid;
 -- the creator of the space holds its admin credential (create_space_graph)
 s:=create_space_graph(platform_id(),NULL,'Share witness','{"allow_subspaces":false,"allow_callouts":true,"allow_guests":true,"inherit_membership":false,"parent_rights_policy":"inherit","visibility":"active"}',(g->>'account_id')::uuid,a);
 t:=create_entity_with_profile('template',s,NULL,'Whiteboard template',p_created_by=>a); INSERT INTO template(id,kind) VALUES(t,'document');
 p:=create_entity_with_profile('post',s,NULL,'Live callout',p_created_by=>a); INSERT INTO post(id,content_kind) VALUES(p,'document');
 r:=create_entity_with_profile('room',s,NULL,'Share room',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO room(id,kind) VALUES(r,'comments');
 tw:=create_entity_with_profile('document',t,NULL,'Template whiteboard',p_doc_type=>'excalidraw',p_created_by=>c);
 lw:=create_entity_with_profile('document',p,NULL,'Live whiteboard',p_doc_type=>'excalidraw',p_created_by=>c);
 rd:=create_entity_with_profile('document',r,NULL,'Room document',p_doc_type=>'excalidraw',p_created_by=>c);
 INSERT INTO document(id,doc_type) VALUES(tw,'excalidraw'),(lw,'excalidraw'),(rd,'excalidraw');
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT jsonb_object_agg(CASE target WHEN tw THEN 'template' WHEN lw THEN 'live' ELSE 'room' END,allowed) INTO va
  FROM public.authz_evaluate(ARRAY[ROW(tw,'PUBLIC_SHARE'),ROW(lw,'PUBLIC_SHARE'),ROW(rd,'PUBLIC_SHARE')]::public.authz_demand[]);
 PERFORM set_config('app.requester',c::text,true); PERFORM set_config('app.actor',c::text,true);
 SELECT jsonb_object_agg(CASE target WHEN tw THEN 'template' WHEN lw THEN 'live' ELSE 'room' END,allowed) INTO vc
  FROM public.authz_evaluate(ARRAY[ROW(tw,'PUBLIC_SHARE'),ROW(lw,'PUBLIC_SHARE'),ROW(rd,'PUBLIC_SHARE')]::public.authz_demand[]);
 IF va IS DISTINCT FROM '{"template":false,"live":true,"room":true}'::jsonb OR vc IS DISTINCT FROM '{"template":false,"live":true,"room":true}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: PUBLIC_SHARE admin % creator %',va,vc; END IF;
 RAISE NOTICE 'ok template_whiteboard_public_share_refused_live_kept';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- A parent member contributes on a public child's
-- callout where legacy READ #125 holds; a member further up, across a PRIVATE intermediate space, neither reads the child
-- nor contributes (legacy #123/#125 reach; the kernel's answer test is criterion-scoped).
DO $$ DECLARE g jsonb; gm uuid; pm uuid; r uuid; p uuid; s uuid; c uuid; vp jsonb; vg jsonb;
BEGIN
 gm:=(create_user_graph(NULL,'r2a10-gm@x','Grand','Member','Grand Member')->>'user_id')::uuid;
 g:=create_user_graph(NULL,'r2a10-pm@x','Parent','Member','Parent Member'); pm:=(g->>'user_id')::uuid;
 r:=create_space_graph(platform_id(),NULL,'Private root','{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,'00000000-0000-0000-0000-00000000000b');
 p:=create_space_graph(r,NULL,'Private parent','{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":true,"parent_rights_policy":"closed"}',NULL,'00000000-0000-0000-0000-00000000000b');
 s:=create_space_graph(p,NULL,'Public child','{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":true,"parent_rights_policy":"inherit"}',NULL,'00000000-0000-0000-0000-00000000000b');
 INSERT INTO credential(actor_id,resource_id,role) VALUES(gm,r,'member'),(pm,r,'member'),(pm,p,'member');
 c:=create_entity_with_profile('post',s,NULL,'Witness callout',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(c,'text');
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::public.authz_scalar
  WHERE entity_id=c AND fact_id='draft_filter' AND (value).string_value IS DISTINCT FROM 'published';
 PERFORM set_config('app.requester',pm::text,true); PERFORM set_config('app.actor',pm::text,true);
 SELECT jsonb_object_agg(CASE target WHEN s THEN 'read' ELSE 'contribute' END,allowed) INTO vp
  FROM public.authz_evaluate(ARRAY[ROW(s,'READ'),ROW(c,'CONTRIBUTE')]::public.authz_demand[]);
 PERFORM set_config('app.requester',gm::text,true); PERFORM set_config('app.actor',gm::text,true);
 SELECT jsonb_object_agg(CASE target WHEN s THEN 'read' ELSE 'contribute' END,allowed) INTO vg
  FROM public.authz_evaluate(ARRAY[ROW(s,'READ'),ROW(c,'CONTRIBUTE')]::public.authz_demand[]);
 IF vp IS DISTINCT FROM '{"read":true,"contribute":true}'::jsonb OR vg IS DISTINCT FROM '{"read":false,"contribute":false}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: parent member % grand member %',vp,vg; END IF;
 RAISE NOTICE 'ok parent_member_contribute_follows_legacy_read';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- #179/space grants CREATE_CALLOUT, not CONTRIBUTE: an inherited contributor (a root member reaching a public
-- child through a public parent) may create callouts there, but gets no upload on the space's storage, which legacy keeps
-- on the space policy (the inherited contributor rule sits on the collaboration, collaboration.service.authorization.ts:178-196).
-- A member of the parent itself creates callouts too: the row asks the READ answer at the space, not at its parent.
DO $$ DECLARE g jsonb; gm uuid; pm uuid; r uuid; p uuid; s uuid; v jsonb;
BEGIN
 g:=create_user_graph(NULL,'r2a10b-gm@x','Root','Member','Root Member'); gm:=(g->>'user_id')::uuid;
 r:=create_space_graph(platform_id(),NULL,'Private root b','{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,'00000000-0000-0000-0000-00000000000b');
 p:=create_space_graph(r,NULL,'Public parent b','{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":true,"parent_rights_policy":"inherit"}',NULL,'00000000-0000-0000-0000-00000000000b');
 s:=create_space_graph(p,NULL,'Public child b','{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":true,"parent_rights_policy":"inherit"}',NULL,'00000000-0000-0000-0000-00000000000b');
 pm:=(create_user_graph(NULL,'r2a10b-pm@x','Parent','Member','Parent Member b')->>'user_id')::uuid;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(gm,r,'member'),(pm,p,'member');
 PERFORM set_config('app.requester',gm::text,true); PERFORM set_config('app.actor',gm::text,true);
 SELECT jsonb_object_agg(lower(privilege::text),allowed) INTO v
  FROM public.authz_evaluate(ARRAY[ROW(s,'CREATE_CALLOUT'),ROW(s,'FILE_UPLOAD')]::public.authz_demand[]);
 IF v IS DISTINCT FROM '{"create_callout":true,"file_upload":false}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: inherited contributor on the space %',v; END IF;
 RAISE NOTICE 'ok inherited_contributor_creates_callouts_without_space_upload';
 PERFORM set_config('app.requester',pm::text,true); PERFORM set_config('app.actor',pm::text,true);
 SELECT jsonb_object_agg(lower(privilege::text),allowed) INTO v
  FROM public.authz_evaluate(ARRAY[ROW(s,'CREATE_CALLOUT')]::public.authz_demand[]);
 IF v IS DISTINCT FROM '{"create_callout":true}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: parent member on the inheriting child %',v; END IF;
 RAISE NOTICE 'ok parent_member_creates_callouts_on_inheriting_child';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- The holder of the entry role leaves it (space member, organization associate); only on that resource.
DO $$ DECLARE g jsonb; m uuid; a uuid; x uuid; c uuid; r uuid; s uuid; s2 uuid; o uuid; v jsonb;
BEGIN
 g:=create_user_graph(NULL,'sl-m@x','Self','Leaver','Self Leaver'); m:=(g->>'user_id')::uuid;
 a:=(create_user_graph(NULL,'sl-a@x','Assoc','Leaver','Assoc Leaver')->>'user_id')::uuid;
 x:=(create_user_graph(NULL,'sl-x@x','Root','Only','Root Only')->>'user_id')::uuid;
 c:=(create_user_graph(NULL,'sl-c@x','Org','Creator','Org Creator')->>'user_id')::uuid;
 r:=create_space_graph(platform_id(),NULL,'Leave root','{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"parent_rights_policy":"inherit","visibility":"active"}',(g->>'account_id')::uuid,'00000000-0000-0000-0000-00000000000b');
 s:=create_space_graph(r,NULL,'Leave child','{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"parent_rights_policy":"inherit"}',NULL,'00000000-0000-0000-0000-00000000000b');
 s2:=create_space_graph(r,NULL,'Leave sibling','{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"parent_rights_policy":"inherit"}',NULL,'00000000-0000-0000-0000-00000000000b');
 o:=(create_organization('selfleave-org','Self Leave Org',p_created_by=>c)->>'organization_id')::uuid;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(m,r,'member'),(m,s,'member'),(a,o,'associate'),(x,r,'member');
 PERFORM set_config('app.requester',m::text,true); PERFORM set_config('app.actor',m::text,true);
 SELECT jsonb_object_agg(CASE target WHEN r THEN 'm_root' WHEN s THEN 'm_child' WHEN s2 THEN 'm_sibling' ELSE 'm_org' END,allowed) INTO v
  FROM public.authz_evaluate(ARRAY[ROW(r,'SELF_LEAVE'),ROW(s,'SELF_LEAVE'),ROW(s2,'SELF_LEAVE'),ROW(o,'SELF_LEAVE')]::public.authz_demand[]);
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT v||jsonb_object_agg(CASE target WHEN o THEN 'a_org' ELSE 'a_root' END,allowed) INTO v
  FROM public.authz_evaluate(ARRAY[ROW(o,'SELF_LEAVE'),ROW(r,'SELF_LEAVE')]::public.authz_demand[]);
 PERFORM set_config('app.requester',x::text,true); PERFORM set_config('app.actor',x::text,true);
 SELECT v||jsonb_object_agg(CASE target WHEN r THEN 'x_root' ELSE 'x_child' END,allowed) INTO v
  FROM public.authz_evaluate(ARRAY[ROW(r,'SELF_LEAVE'),ROW(s,'SELF_LEAVE')]::public.authz_demand[]);
 IF v IS DISTINCT FROM '{"m_root":true,"m_child":true,"m_sibling":false,"m_org":false,"a_org":true,"a_root":false,"x_root":true,"x_child":false}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: self leave %',v; END IF;
 RAISE NOTICE 'ok self_leave_entry_role_holder_only';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- Platform support's #181 CONTRIBUTE is kept on live callouts only.
-- Support's separate UPDATE on a template document is allowed
-- to give UPDATE_CONTENT under contributors mode.
DO $$ DECLARE g jsonb; u uuid; s uuid; t uuid; c uuid; d uuid; lc uuid; ld uuid; v jsonb;
BEGIN
 g:=create_user_graph(NULL,'r2-authz-7b@x','Support','Witness','Support Witness'); u:=(g->>'user_id')::uuid;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(u,platform_id(),'support');
 s:=create_space_graph(platform_id(),NULL,'Support witness','{"allow_subspaces":false,"allow_callouts":true,"allow_platform_support_as_admin":true,"inherit_membership":false,"parent_rights_policy":"inherit","visibility":"active"}',(g->>'account_id')::uuid,'00000000-0000-0000-0000-00000000000b');
 t:=create_entity_with_profile('template',s,NULL,'Callout template',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO template(id,kind) VALUES(t,'post');
 c:=create_entity_with_profile('post',t,NULL,'Template callout',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(c,'document');
 lc:=create_entity_with_profile('post',s,NULL,'Live callout',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(lc,'document');
 d:=create_entity_with_profile('document',c,NULL,'Template whiteboard',p_doc_type=>'excalidraw',p_created_by=>'00000000-0000-0000-0000-00000000000b');
 ld:=create_entity_with_profile('document',lc,NULL,'Live whiteboard',p_doc_type=>'excalidraw',p_created_by=>'00000000-0000-0000-0000-00000000000b');
 INSERT INTO document(id,doc_type) VALUES(d,'excalidraw'),(ld,'excalidraw');
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,'contributors')::public.authz_scalar WHERE entity_id IN (d,ld) AND fact_id='content_update';
 PERFORM set_config('app.requester',u::text,true); PERFORM set_config('app.actor',u::text,true);
 SELECT jsonb_object_agg((CASE target WHEN d THEN 'template_' ELSE 'live_' END)||lower(privilege::text),allowed) INTO v
  FROM public.authz_evaluate(ARRAY[ROW(d,'UPDATE_CONTENT'),ROW(ld,'UPDATE_CONTENT'),
    ROW(d,'UPDATE'),ROW(d,'CONTRIBUTE'),ROW(ld,'CONTRIBUTE')]::public.authz_demand[]);
 IF v IS DISTINCT FROM '{"live_contribute":true,"live_update_content":true,"template_contribute":false,"template_update":true,"template_update_content":true}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: platform support contributors-mode rights %',v; END IF;
 RAISE NOTICE 'ok platform_support_contribute_stops_at_callout_templates';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- The fill trigger sets both entity types from entity, overwriting a caller's
-- value; the composite keys refuse a wrong type written past it, and a missing holder fails loudly.
DO $$ DECLARE g jsonb; u uuid; s uuid; c public.credential;
BEGIN
 g:=create_user_graph(NULL,'seedcred@x','Typed','Witness','Typed Witness'); u:=(g->>'user_id')::uuid;
 s:=create_space_graph(platform_id(),NULL,'Typed witness','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,'00000000-0000-0000-0000-00000000000b');
 INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) VALUES(u,s,'member','organization','user') RETURNING * INTO c;
 IF c.actor_type IS DISTINCT FROM 'user' OR c.resource_type IS DISTINCT FROM 'space' THEN
  RAISE EXCEPTION 'assertion failed: caller types kept %/%',c.actor_type,c.resource_type; END IF;
 BEGIN
  UPDATE credential SET actor_type='organization' WHERE id=c.id;
  RAISE EXCEPTION 'assertion failed: a wrong holder type admitted';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 BEGIN
  INSERT INTO credential(actor_id,resource_id,role) VALUES(uuidv7(),s,'member');
  RAISE EXCEPTION 'assertion failed: a credential without a holder admitted';
 -- the role admission refuses a holder-less row first; NOT NULL stays the backstop where it does not run
 EXCEPTION WHEN not_null_violation OR SQLSTATE 'AKR01' THEN NULL; END;
 RAISE NOTICE 'ok credential_types_filled_from_entity_and_kept_by_keys';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- Recipient contact admission: the other actor of a direct room switching its
-- contact fact any_registered -> nobody withdraws the sender's CREATE_MESSAGE on that actor only; the sender keeps READ
-- and CREATE_MESSAGE in the room, and sending in a group room is unaffected.
DO $$ DECLARE a uuid; b uuid; home_ uuid; d uuid; gr uuid; v1 jsonb; v2 jsonb; p uuid[];
BEGIN
 a:=(create_user_graph(NULL,'contact-sender@x','Contact','Sender','Contact Sender')->>'user_id')::uuid;
 b:=(create_user_graph(NULL,'contact-peer@x','Contact','Peer','Contact Peer')->>'user_id')::uuid;
 SELECT id INTO STRICT home_ FROM entity WHERE parent_id=platform_id() AND entity_type='messaging';
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true); PERFORM set_write_actor(a);
 p:=string_to_array(conversation_pair(a,b),':')::uuid[];
 d:=create_entity_with_profile('room',home_,NULL,'Contact direct',p_created_by=>a); INSERT INTO room(id,kind,pair_key) VALUES(d,'direct',conversation_pair(a,b));
 gr:=create_entity_with_profile('room',home_,NULL,'Contact group',p_created_by=>a); INSERT INTO room(id,kind) VALUES(gr,'group');
 INSERT INTO credential(actor_id,resource_id,role) VALUES(a,d,'admin'),(b,d,'admin'),(a,gr,'member'),(b,gr,'member');
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT jsonb_object_agg(CASE target WHEN b THEN 'target' WHEN d THEN 'direct_'||privilege::text ELSE 'group' END,allowed) INTO v1
  FROM public.authz_evaluate(ARRAY[ROW(b,'CREATE_MESSAGE'),ROW(d,'READ'),ROW(d,'CREATE_MESSAGE'),ROW(gr,'CREATE_MESSAGE')]::public.authz_demand[]);
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,'nobody')::public.authz_scalar WHERE entity_id=b AND fact_id='contact';
 IF NOT FOUND THEN
  INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES(b,'user','contact',ROW('string',NULL,NULL,'nobody')::public.authz_scalar);
 END IF;
 SELECT jsonb_object_agg(CASE target WHEN b THEN 'target' WHEN d THEN 'direct_'||privilege::text ELSE 'group' END,allowed) INTO v2
  FROM public.authz_evaluate(ARRAY[ROW(b,'CREATE_MESSAGE'),ROW(d,'READ'),ROW(d,'CREATE_MESSAGE'),ROW(gr,'CREATE_MESSAGE')]::public.authz_demand[]);
 IF v1 IS DISTINCT FROM '{"target":true,"direct_READ":true,"direct_CREATE_MESSAGE":true,"group":true}'::jsonb
  OR v2 IS DISTINCT FROM '{"target":false,"direct_READ":true,"direct_CREATE_MESSAGE":true,"group":true}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: contact any_registered % nobody %',v1,v2; END IF;
 RAISE NOTICE 'ok contact_nobody_withdraws_target_message_only';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- A credential carries only a role credential_allowed_role declares for its resource type (and parent
-- type); any actor kind may hold it. The holders trigger refuses an insert (AKR01), and the importer, which disables both triggers, counts its load with the same predicate and fails closed.
-- Outbox delivery is code, not a declared value; every outbox kind requires authoring.
DO $$ DECLARE id_ uuid:=platform_id(); original_ text; value_ text;
BEGIN
 SELECT display_name INTO original_ FROM profile WHERE entity_id=id_;
 FOREACH value_ IN ARRAY ARRAY['',repeat('x',129),'   '] LOOP
  BEGIN
   UPDATE profile SET display_name=value_ WHERE entity_id=id_;
   RAISE EXCEPTION 'profile length accepted invalid value';
  EXCEPTION WHEN check_violation THEN NULL;
  END;
 END LOOP;
 UPDATE profile SET display_name='ab' WHERE entity_id=id_;
 UPDATE profile SET display_name='  名  ' WHERE entity_id=id_;
 UPDATE profile SET display_name=repeat('é',128) WHERE entity_id=id_;
 UPDATE profile SET display_name=' 名称名 ' WHERE entity_id=id_;
 UPDATE profile SET display_name=original_ WHERE entity_id=id_;
 RAISE NOTICE 'ok profile_display_name_length_unicode_and_trim';
 BEGIN
  UPDATE attribute_type SET governs='options' WHERE kind='outbox';
  RAISE EXCEPTION 'outbox schema target accepted options';
 EXCEPTION WHEN check_violation THEN NULL;
 END;
 BEGIN
  UPDATE attribute_type SET governs='unknown' WHERE namespace='core' AND name='purpose';
  RAISE EXCEPTION 'schema target accepted undeclared value';
 EXCEPTION WHEN check_violation THEN NULL;
 END;
 RAISE NOTICE 'ok registry_schema_target_constraint';
END $$;

SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
ROLLBACK;


BEGIN;

-- Exercise the declared grammar together with the provider's refused-character rule.

SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
ROLLBACK;

BEGIN;
SELECT assert_ok('native_message_has_no_deferred_finalizer', NOT EXISTS(
 SELECT FROM pg_trigger WHERE tgrelid='message'::regclass AND NOT tgisinternal AND tgdeferrable));
-- The message handler is code, not a declared value
-- Sync snapshot token: writer xid and ms order belong to the message's scope.
DO $$ DECLARE home_ uuid; rooms_ uuid[]:='{}'; room_ uuid; message_kind_ uuid;
 body_ jsonb:='{"body":"sync probe","refs":{"actors":[],"subjects":[]}}';
BEGIN
 SELECT id INTO STRICT home_ FROM entity WHERE parent_id=platform_id() AND entity_type='messaging';
 SELECT id INTO STRICT message_kind_ FROM attribute_type WHERE namespace='native' AND name='text';
 FOR i IN 1..2 LOOP
  room_:=create_entity_with_profile('room',home_,NULL,'Sync timestamp witness',p_created_by=>'00000000-0000-0000-0000-00000000000b');
  INSERT INTO room(id,kind) VALUES(room_,'group');
  rooms_:=array_append(rooms_,room_);
 END LOOP;
 INSERT INTO message(scope_id,kind_id,payload,origin_server_ts) VALUES
  (rooms_[1],message_kind_,body_,42),(rooms_[1],message_kind_,body_,43),(rooms_[2],message_kind_,body_,42);
 IF (SELECT array_agg(origin_server_ts ORDER BY origin_server_ts) FROM message WHERE scope_id=rooms_[1]) IS DISTINCT FROM ARRAY[42,43]::bigint[]
  OR (SELECT min(origin_server_ts) FROM message WHERE scope_id=rooms_[2]) IS DISTINCT FROM 42::bigint
  OR EXISTS(SELECT FROM message WHERE scope_id=ANY(rooms_) AND tx<>pg_current_xact_id()) THEN
  RAISE EXCEPTION 'message scope timestamp or writer xid differs'; END IF;
 RAISE NOTICE 'ok native_message_snapshot_stamp_and_room_order';
END $$;
ROLLBACK;

BEGIN;
-- No conversation entity; direct and group rooms are children of messaging ...0002 and hold
-- member credentials (db/seed/types/credential_allowed_role.tsv room member rows; granted
-- under GRANT with no holder cap, the 100-holder limit is an application check).
DO $$ DECLARE conversation_ uuid; actor_ uuid; ids_ uuid[]:='{}'; i integer; rule_ record;
BEGIN
 BEGIN
  UPDATE entity_type_config SET options=options||'{"max_members":0}'::jsonb WHERE entity_type='room';
  RAISE EXCEPTION 'retired conversation member option admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok native_conversation_capacity_uses_typed_declaration';
 conversation_:=create_entity_with_profile('room','00000000-0000-0000-0000-000000000002',NULL,'Limit witness',p_created_by=>'00000000-0000-0000-0000-00000000000b');
 INSERT INTO room(id,kind) VALUES(conversation_,'group');
 SELECT (r.policy).* INTO rule_ FROM public.authz_credential_role_selection(ARRAY[
  ROW(conversation_,'member',ROW('exact','user')::public.authz_actor_selector)::public.authz_credential_role_key],false) r;
 IF rule_.max_holders IS NOT NULL OR rule_.count_scope IS DISTINCT FROM 'role'::public.authz_count_scope OR rule_.grant_privilege IS DISTINCT FROM 'GRANT'::public.authz_privilege THEN RAISE EXCEPTION 'member declaration not resolved'; END IF;
 RAISE NOTICE 'ok native_conversation_member_capacity_declaration';
 FOR i IN 1..100 LOOP
  actor_:=(create_user_graph('native-limit-'||i,'native-limit-'||i||'@example.test','Native','Limit','Native limit')->>'user_id')::uuid;
  ids_:=array_append(ids_,actor_);
 END LOOP;
 INSERT INTO credential(actor_id,resource_id,role) SELECT unnest(ids_),conversation_,'member';
 UPDATE credential_allowed_role SET max_holders=50 WHERE resource_type='room' AND role::public.authz_relation='member'::public.authz_relation;
 IF (SELECT count(*) FROM credential WHERE resource_id=conversation_ AND role::public.authz_relation='member'::public.authz_relation)<>100 THEN RAISE EXCEPTION 'lower typed capacity removed historical holders'; END IF;
 RAISE NOTICE 'ok native_conversation_lower_limit_keeps_historical_holders';
END $$;
ROLLBACK;

BEGIN;
SET CONSTRAINTS ALL IMMEDIATE;
ROLLBACK;
BEGIN;
SET CONSTRAINTS ALL IMMEDIATE;
ROLLBACK;

BEGIN;
DO $$
DECLARE actor_ uuid; provider_ uuid:=uuidv7(); other_ uuid:=uuidv7(); correlation_ uuid:=uuidv7(); rejected boolean;
BEGIN
 PERFORM set_config('app.requester','00000000-0000-0000-0000-00000000000b',true);
 PERFORM set_config('app.actor','00000000-0000-0000-0000-00000000000b',true);
 actor_:=(create_user_graph('binding-guard','binding-guard@example.invalid','Binding','Guard','Binding Guard',provider_)->>'user_id')::uuid;
 UPDATE identity_binding SET state='unconfirmed' WHERE actor_id=actor_;
 rejected:=false;
 BEGIN INSERT INTO identity_binding VALUES(actor_,'kratos',other_::text,'bound',now(),NULL);
 EXCEPTION WHEN unique_violation THEN rejected:=true; END;
 IF NOT rejected THEN RAISE EXCEPTION 'unconfirmed identity lost unique live slot'; END IF;
 UPDATE identity_binding SET state='bound' WHERE actor_id=actor_;
 UPDATE identity_binding SET state='deleted',deleted_at=now() WHERE actor_id=actor_;
 INSERT INTO identity_binding VALUES(actor_,'kratos',other_::text,'bound',now(),NULL);
 IF (SELECT count(*) FROM identity_binding WHERE actor_id=actor_)<>2 THEN RAISE EXCEPTION 'deleted binding history missing'; END IF;
 RAISE NOTICE 'ok identity_binding_unconfirmed_reserved_and_retired_history';
 INSERT INTO audit_entry(category,action,subject_id,correlation_id,outcome) VALUES('email_change','email_change',actor_,correlation_,'completed');
 rejected:=false;
 BEGIN INSERT INTO audit_entry(category,action,subject_id,correlation_id,outcome) VALUES('email_change','email_change',actor_,correlation_,'completed');
 EXCEPTION WHEN unique_violation THEN rejected:=true; END;
 IF NOT rejected THEN RAISE EXCEPTION 'duplicate completed audit admitted'; END IF;
 INSERT INTO audit_entry(category,action,subject_id,correlation_id,outcome,payload)
 VALUES('email_change','session_invalidation',actor_,correlation_,'failed','{"reason_detail":"provider unavailable"}');
 IF (SELECT count(*) FROM audit_entry WHERE correlation_id=correlation_)<>2 THEN RAISE EXCEPTION 'session invalidation audit conflated with completion'; END IF;
 RAISE NOTICE 'ok email_change_durable_completion_unique_with_supplemental_action';
END $$;
ROLLBACK;


-- The sole actor reference identifies the created account for all three consumers.


BEGIN;
DO $$
DECLARE graph jsonb; actor_ uuid; account_ uuid; allowance uuid; extra uuid; free_ uuid; premium uuid;
  root_ uuid; row_ record;
BEGIN
  graph:=create_user_graph('entitlement-create-probe','entitlement-create@example.test','Quota','Probe','Quota probe');
  actor_:=(graph->>'user_id')::uuid; account_:=(graph->>'account_id')::uuid;
  INSERT INTO license_plan(name,scope) VALUES('Creation allowance','account') RETURNING id INTO allowance;
  INSERT INTO plan_entitlement VALUES(allowance,'account-space-free',1),(allowance,'account-space-premium',0),
    (allowance,'account-innovation-pack',1);
  INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(allowance,account_);
  INSERT INTO license_plan(name,scope) VALUES('Creation free','space') RETURNING id INTO free_;
  INSERT INTO plan_entitlement VALUES(free_,'space-free',99);
  INSERT INTO license_plan(name,scope) VALUES('Creation premium','space') RETURNING id INTO premium;
  INSERT INTO plan_entitlement VALUES(premium,'space-premium',999);
  IF jsonb_array_length(entitlement_catalog())<>(SELECT count(*) FROM entity_type_config c,
    LATERAL jsonb_object_keys(c.options->'entitlements') WHERE c.entity_type='account') OR
    NOT entitlement_catalog() @> '[{"name":"account-space-free","effectiveEntitlement":"space-free","creationKinds":[{"entityType":"space","kind":"space"}]}]' THEN
    RAISE EXCEPTION 'catalog lost registry declarations';
  END IF;
  RAISE NOTICE 'ok entitlement_catalog_projection';
  -- a tier the account's default plans outrank is never offered (space_creation_plans); premium as a user
  -- default promotes free, and premium itself stays offered
  UPDATE license_plan SET auto_assign_to='{user}' WHERE id=premium;
  IF EXISTS(SELECT 1 FROM space_creation_plans(ARRAY[account_],'{space}') WHERE plan_id=free_)
    OR NOT EXISTS(SELECT 1 FROM space_creation_plans(ARRAY[account_],'{space}') WHERE plan_id=premium) THEN
    RAISE EXCEPTION 'canCreate admitted a tier promoted by defaults'; END IF;
  UPDATE license_plan SET auto_assign_to='{}' WHERE id=premium;
  RAISE NOTICE 'ok creation_plans_exclude_tiers_promoted_by_defaults';

  UPDATE license_plan SET auto_assign_to='{user}' WHERE id=free_;
  root_:=create_space_graph(platform_id(),NULL,'Quota root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,actor_); -- switches and parent rights policy are space facts
  PERFORM assign_space_base_plans(root_,actor_,free_);
  PERFORM assign_space_base_plans(root_,actor_,free_);
  IF (SELECT count(*) FROM plan_assignment WHERE target_entity_id=root_)<>1 OR
    (SELECT usage FROM account_entitlements(ARRAY[account_]) WHERE entitlement='account-space-free') IS DISTINCT FROM 1 THEN
    RAISE EXCEPTION 'default/selected dedup or flag usage incorrect'; END IF;
  RAISE NOTICE 'ok entitlement_physical_assignment_and_usage';
  IF EXISTS(SELECT 1 FROM space_entitlements(root_) WHERE quantity IS NOT NULL) THEN
    RAISE EXCEPTION 'numeric space grant escaped flag semantics';
  END IF;
  BEGIN
    INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(allowance,root_);
    RAISE EXCEPTION 'account plan assigned to space';
  EXCEPTION WHEN SQLSTATE 'AKL02' THEN NULL; END;
  BEGIN
    INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(free_,account_);
    RAISE EXCEPTION 'space plan assigned to account';
  EXCEPTION WHEN SQLSTATE 'AKL02' THEN NULL; END;
  BEGIN
    UPDATE license_plan SET scope='account' WHERE id=free_;
    RAISE EXCEPTION 'assigned plan scope changed';
  EXCEPTION WHEN SQLSTATE 'AKL02' THEN NULL; END;
  INSERT INTO license_plan(name,scope) VALUES('Creation unlimited','account') RETURNING id INTO extra;
  INSERT INTO plan_entitlement VALUES(extra,'account-space-free',NULL);
  INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(extra,account_);
  SELECT * INTO row_ FROM account_entitlements(ARRAY[account_]) WHERE entitlement='account-space-free';
  IF row_.quantity IS NOT NULL OR row_.usage<>1 THEN
    RAISE EXCEPTION 'unlimited grant did not dominate finite grant';
  END IF;
  UPDATE plan_assignment SET expires_at=now()-interval '1 second' WHERE plan_id=extra;
  IF (SELECT quantity FROM account_entitlements(ARRAY[account_]) WHERE entitlement='account-space-free') IS DISTINCT FROM 1 THEN
    RAISE EXCEPTION 'expired grant counted';
  END IF;
  UPDATE license_plan SET enabled=false WHERE id=allowance;
  IF (SELECT quantity FROM account_entitlements(ARRAY[account_]) WHERE entitlement='account-space-free') IS DISTINCT FROM 0 THEN
    RAISE EXCEPTION 'disabled grant counted';
  END IF;
  UPDATE license_plan SET enabled=true WHERE id=allowance;
  UPDATE plan_assignment SET expires_at=now()-interval '1 second' WHERE target_entity_id=root_;
  IF (SELECT usage FROM account_entitlements(ARRAY[account_]) WHERE entitlement='account-space-free') IS DISTINCT FROM 0 THEN
    RAISE EXCEPTION 'expired space tier consumed quota';
  END IF;
  RAISE NOTICE 'ok entitlement_physical_unlimited_active_only';
  DELETE FROM plan_entitlement WHERE plan_id=extra;
END $$;

-- A tier flag cannot charge a hosted kind outside that quota's declared kind map.
DO $$ DECLARE g jsonb; u uuid; a uuid; p uuid; t uuid; r uuid; k public.authz_entity_type;
BEGIN
 g:=create_user_graph(NULL,'quota-kind@example.test','Quota','Kind','Quota kind');
 u:=(g->>'user_id')::uuid; a:=(g->>'account_id')::uuid;
 INSERT INTO license_plan(name,scope) VALUES('Kind quotas','account') RETURNING id INTO p;
 INSERT INTO plan_entitlement VALUES(p,'account-space-free',2),(p,'account-innovation-pack',2),(p,'account-innovation-hub',2);
 INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES(p,a);
 INSERT INTO license_plan(name,scope) VALUES('Kind tier flag','space') RETURNING id INTO t;
 INSERT INTO plan_entitlement VALUES(t,'space-free',NULL);
 -- packs and hubs are entity types on the account, not spaces, so no space tier plan attaches to them
 FOREACH k IN ARRAY ARRAY['innovation_pack','innovation_hub']::public.authz_entity_type[] LOOP
  r:=create_entity_with_profile(k,a,NULL,'Kind quota '||k,NULL,NULL,u);
  IF k='innovation_pack' THEN INSERT INTO innovation_pack(id) VALUES(r); ELSE INSERT INTO innovation_hub(id,subdomain) VALUES(r,'kind-quota-hub'); END IF;
 END LOOP;
 IF (SELECT usage FROM account_entitlements(ARRAY[a]) WHERE entitlement='account-space-free') IS DISTINCT FROM 0
 OR (SELECT usage FROM account_entitlements(ARRAY[a]) WHERE entitlement='account-innovation-pack') IS DISTINCT FROM 1
 OR (SELECT usage FROM account_entitlements(ARRAY[a]) WHERE entitlement='account-innovation-hub') IS DISTINCT FROM 1 THEN
  RAISE EXCEPTION 'hosted kind charged outside declared quota mapping';
 END IF;
 RAISE NOTICE 'ok entitlement_hosted_kind_quota_isolation';
END $$;
-- Membership declarations: final-row identity claims, cumulative ancestry, immutable floors.
DO $$ DECLARE g jsonb; u uuid; a uuid; root_ uuid; middle_ uuid; leaf_ uuid; other_ uuid;
deepest uuid; parent_ uuid; request_ uuid; missing_ uuid:=uuidv7();
BEGIN
 g:=create_user_graph(NULL,'membership-model@example.test','Member','Model','Member model');
 u:=(g->>'user_id')::uuid; a:=(g->>'account_id')::uuid;
 root_:=create_space_graph(platform_id(),NULL,'Membership root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,platform_id()); -- switches and parent rights policy are space facts
 middle_:=create_space_graph(root_,NULL,'Membership middle','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
 leaf_:=create_space_graph(middle_,NULL,'Membership leaf','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
 other_:=create_space_graph(platform_id(),NULL,'Membership other','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,platform_id()); -- switches and parent rights policy are space facts
 IF (SELECT (r.policy).actor_type FROM public.authz_credential_role_selection(ARRAY[
  ROW(root_,'member',ROW('exact','user')::public.authz_actor_selector)::public.authz_credential_role_key],false) r)
  IS DISTINCT FROM ROW('exact','user')::public.authz_actor_selector
 OR EXISTS(SELECT FROM public.authz_credential_role_selection(ARRAY(
  SELECT ROW(root_,'member',ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM entity a WHERE a.id=missing_),false)) THEN RAISE EXCEPTION 'typed role resolver failed'; END IF;
 INSERT INTO credential_allowed_role(resource_type,resource_id,role,actor_type,entry_modes,holder_floor,invitation_target_binding,direct_grant_new_holder)
 VALUES('space',root_,'member',ROW('exact','user')::public.authz_actor_selector,'{invite}','immediate','none','never');
 IF (SELECT (r.policy).entry_modes FROM public.authz_credential_role_selection(ARRAY(
  SELECT ROW(root_,'member',ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM entity a WHERE a.id=u),false) r) IS DISTINCT FROM ARRAY['invite']::public.authz_entry_mode[] THEN
  RAISE EXCEPTION 'typed role overlay ignored'; END IF;
 DELETE FROM credential_allowed_role WHERE resource_id=root_;
 RAISE NOTICE 'ok membership_type_resolver_overlay';
 -- the generic check requires the
 -- same role on the resource's parent (the every-ancestor literal check is replaced); a leaf member needs the middle one.
 SET CONSTRAINTS ALL IMMEDIATE;
 SET CONSTRAINTS ALL DEFERRED;
 BEGIN
  INSERT INTO credential(actor_id,resource_id,role) VALUES(u,leaf_,'member');
  SET CONSTRAINTS credential_membership_chain IMMEDIATE;
  RAISE EXCEPTION 'leaf member accepted without its parent role';
 EXCEPTION WHEN SQLSTATE 'AKR04' THEN NULL; END;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(u,root_,'member');
 INSERT INTO credential(actor_id,resource_id,role) VALUES(u,middle_,'member');
 INSERT INTO credential(actor_id,resource_id,role) VALUES(u,leaf_,'member');
 SET CONSTRAINTS credential_membership_chain IMMEDIATE;
 SET CONSTRAINTS credential_membership_chain DEFERRED;
 RAISE NOTICE 'ok membership_every_ancestor_required';
 deepest:=public.create_membership_request(uuidv7(),leaf_,'membership_invitation',NULL,'chain@example.test',ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,u,now(),NULL,false); -- no invitee argument
 parent_:=public.create_membership_request(uuidv7(),middle_,'membership_invitation',NULL,'chain@example.test',ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,u,now(),deepest,false); -- no invitee argument
 request_:=public.create_membership_request(uuidv7(),root_,'membership_invitation',NULL,'chain@example.test',ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,u,now(),parent_,false); -- no invitee argument
 BEGIN
  UPDATE membership_request SET parent_request_id=id WHERE id=deepest;
  RAISE EXCEPTION 'request self link accepted';
 EXCEPTION WHEN SQLSTATE 'AKR04' OR check_violation THEN NULL; END;
 BEGIN
  DELETE FROM membership_request WHERE id=deepest;
  RAISE EXCEPTION 'referenced request deleted';
 EXCEPTION WHEN foreign_key_violation OR restrict_violation THEN NULL; END;
 UPDATE membership_request SET actor_id=u,email=NULL WHERE id=deepest;
 UPDATE membership_request SET actor_id=u,email=NULL WHERE id=parent_;
 UPDATE membership_request SET actor_id=u,email=NULL WHERE id=request_;
 RAISE NOTICE 'ok membership_request_link_foreign_key_and_claim';
 DELETE FROM credential WHERE actor_id=u AND role::public.authz_relation='member';
 -- Move every linked resource together: final ancestry is preserved.
 UPDATE entity SET parent_id=other_ WHERE id=root_;
 UPDATE space SET account_id=NULL WHERE id=root_;
 SET CONSTRAINTS entity_reparent,space_hosting IMMEDIATE;
 SET CONSTRAINTS entity_reparent,space_hosting DEFERRED;
 UPDATE entity SET parent_id=platform_id() WHERE id=root_;
 UPDATE space SET account_id=a WHERE id=root_;
 SET CONSTRAINTS entity_reparent,space_hosting IMMEDIATE;
 SET CONSTRAINTS entity_reparent,space_hosting DEFERRED;
 -- Terminal history does not veto a later hierarchy change.
 UPDATE membership_request SET state='rejected' WHERE id IN(deepest,parent_,request_);
 UPDATE membership_request SET state='archived' WHERE id IN(deepest,parent_,request_);
 UPDATE entity SET parent_id=other_ WHERE id=middle_;
 SET CONSTRAINTS entity_reparent IMMEDIATE;
 UPDATE entity SET parent_id=root_ WHERE id=middle_;
 SET CONSTRAINTS entity_reparent IMMEDIATE;
 SET CONSTRAINTS entity_reparent DEFERRED;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(u,root_,'member'),(u,middle_,'member'),(u,leaf_,'member');
 RAISE NOTICE 'ok membership_request_reparent_final_rows';
END $$;
DO $$ DECLARE g jsonb; u uuid; a uuid; r uuid; leaf_ uuid; root_req uuid; old_root uuid; old_req uuid; fresh_req uuid;
BEGIN
 g:=create_user_graph(NULL,'terminal-claim@example.test','Terminal','Claim','Terminal claim');
 u:=(g->>'user_id')::uuid; a:=(g->>'account_id')::uuid;
 r:=create_space_graph(platform_id(),NULL,'Terminal root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,platform_id()); leaf_:=create_space_graph(r,NULL,'Terminal leaf','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
 root_req:=public.create_membership_request(uuidv7(),leaf_,'membership_invitation',NULL,'history@example.test',ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,u,now(),NULL,false); -- no invitee argument
 old_req:=public.create_membership_request(uuidv7(),r,'membership_invitation',NULL,'history@example.test',ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,u,now(),root_req,false); -- no invitee argument
 UPDATE membership_request SET state='rejected' WHERE id IN(root_req,old_req);
 UPDATE membership_request SET state='archived' WHERE id=root_req;
 old_root:=root_req;
 UPDATE membership_request SET state='archived' WHERE id=old_req;
 root_req:=public.create_membership_request(uuidv7(),leaf_,'membership_invitation',NULL,'history@example.test',ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,u,now(),NULL,false); -- no invitee argument
 fresh_req:=public.create_membership_request(uuidv7(),r,'membership_invitation',NULL,'history@example.test',ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,u,now(),root_req,false); -- no invitee argument
 UPDATE membership_request SET actor_id=u,email=NULL WHERE id IN(root_req,fresh_req);
 IF (SELECT actor_id IS NULL AND email='history@example.test' AND parent_request_id=old_root AND state='archived' FROM membership_request WHERE id=old_req) IS NOT TRUE THEN
  RAISE EXCEPTION 'terminal request identity was rewritten';
 END IF;
 RAISE NOTICE 'ok membership_reinvited_email_claim_preserves_terminal_history';
END $$;
SAVEPOINT m1_space_placement;
DO $$ DECLARE g jsonb; a uuid; root_ uuid; child_ uuid; pack_ uuid; home_ uuid; vc_ uuid; kb_ uuid; forum_ uuid; t uuid; body_ uuid;
BEGIN
 g:=create_user_graph(NULL,'placement@example.test','Placement','Test','Placement test'); a:=(g->>'account_id')::uuid;
 root_:=create_space_graph(platform_id(),NULL,'Placement root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,platform_id()); -- switches and parent rights policy are space facts
 child_:=create_space_graph(root_,NULL,'Placement child','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
 -- packs, hubs, knowledge bases and the forum are entity types; their placement is the
 -- declared hierarchy (AKH02), not a space kind (space_hosting).
 pack_:=create_entity_with_profile('innovation_pack',a,NULL,'Placement pack',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO innovation_pack(id) VALUES(pack_);
 home_:=create_entity_with_profile('innovation_hub',a,NULL,'Placement homepage',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO innovation_hub(id,subdomain) VALUES(home_,'placement-hub');
 vc_:=create_entity_with_profile('virtual_contributor',a,NULL,'Placement VC',p_created_by=>'00000000-0000-0000-0000-00000000000b');
 INSERT INTO agent(id,entity_type,kind,status) VALUES(vc_,'virtual_contributor','vc','ready');
 kb_:=create_entity_with_profile('knowledge_base',vc_,NULL,'Placement knowledge',p_created_by=>'00000000-0000-0000-0000-00000000000b');
 forum_:='00000000-0000-0000-0000-000000000005';
 t:=create_entity_with_profile('template',pack_,NULL,'Placement template',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO template(id,kind) VALUES(t,'space');
 body_:=create_space_graph(t,NULL,'Placement authoring','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id());
 SET CONSTRAINTS space_hosting,credential_membership_chain,entity_reparent IMMEDIATE;
 SET CONSTRAINTS ALL DEFERRED;
 BEGIN
  PERFORM create_space_graph(pack_,NULL,'Invalid pack child','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); SET CONSTRAINTS space_hosting IMMEDIATE;
  RAISE EXCEPTION 'pack admitted a space child';
 EXCEPTION WHEN SQLSTATE 'AKH02' THEN NULL; END;
 BEGIN
  PERFORM create_space_graph(home_,NULL,'Invalid homepage child','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); SET CONSTRAINTS space_hosting IMMEDIATE;
  RAISE EXCEPTION 'homepage admitted a space child';
 EXCEPTION WHEN SQLSTATE 'AKH02' THEN
  IF SQLERRM NOT LIKE '%innovation_hub%' THEN RAISE EXCEPTION 'placement refusal omitted actual parent kind'; END IF;
 END;
 RAISE NOTICE 'ok homepage_lists_spaces_without_parenting_them';
 BEGIN
  PERFORM create_entity_with_profile('knowledge_base',a,NULL,'Invalid account knowledge',p_created_by=>'00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'account admitted knowledge base';
 EXCEPTION WHEN SQLSTATE 'AKH02' THEN NULL; END;
 BEGIN
  PERFORM create_entity_with_profile('innovation_pack',root_,NULL,'Invalid nested pack',p_created_by=>'00000000-0000-0000-0000-00000000000b');
  RAISE EXCEPTION 'space admitted a nested pack';
 EXCEPTION WHEN SQLSTATE 'AKH02' THEN NULL; END;
 BEGIN
  PERFORM create_entity_with_profile('forum',platform_id(),NULL,'Second forum',p_created_by=>'00000000-0000-0000-0000-00000000000b');
  SET CONSTRAINTS ALL IMMEDIATE;
  RAISE EXCEPTION 'second forum admitted';
 EXCEPTION WHEN SQLSTATE 'AKS02' OR unique_violation OR check_violation THEN NULL; END;
 -- (the space-kind change beneath a child left with space.kind)
 SET CONSTRAINTS ALL IMMEDIATE;
 RAISE NOTICE 'ok declared_space_kind_placement_and_tutorial_set';
END $$;
ROLLBACK TO SAVEPOINT m1_space_placement;
RELEASE SAVEPOINT m1_space_placement;
SET CONSTRAINTS ALL DEFERRED;
DO $$ DECLARE g jsonb; caller_ uuid; other_ uuid; org_ uuid;
BEGIN
 g:=create_user_graph(NULL,'acting-for@example.test','Acting','For','Acting for'); caller_:=(g->>'user_id')::uuid;
 g:=create_user_graph(NULL,'acting-other@example.test','Other','Actor','Other actor'); other_:=(g->>'user_id')::uuid;
 org_:=create_entity_with_profile('organization',platform_id(),NULL,'Acting organization',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO organization(id) VALUES(org_); -- required creator
 INSERT INTO credential(actor_id,resource_id,role) VALUES(caller_,org_,'admin');
 IF actor_acts_for(caller_,caller_) IS NOT TRUE OR actor_acts_for(caller_,org_) IS NOT TRUE
  OR actor_acts_for(other_,org_) OR actor_acts_for(caller_,other_) OR actor_acts_for(NULL,org_)
  OR actor_acts_for(uuidv7(),uuidv7()) OR actor_acts_for(platform_id(),platform_id()) THEN
  RAISE EXCEPTION 'acting-for differs from declared live actor agency'; END IF;
 DELETE FROM credential WHERE actor_id=caller_ AND resource_id=org_;
 IF actor_acts_for(caller_,org_) THEN RAISE EXCEPTION 'revoked agency retained acting-for'; END IF;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(caller_,org_,'admin');
 -- no organisation suspension state; the inactive-subject step left.
 RAISE NOTICE 'ok actor_acts_for_canonical_agency_and_liveness';
END $$;
DO $$ DECLARE g jsonb; effective_ uuid; requester_ uuid:='00000000-0000-0000-0000-00000000000b'; r uuid; saved_actor text:=current_setting('app.actor',true); saved_requester text:=current_setting('app.requester',true);
BEGIN
 g:=create_user_graph(NULL,'scoped-relationship@example.test','Scoped','Actor','Scoped actor'); effective_:=(g->>'user_id')::uuid;
 r:=create_space_graph(platform_id(),NULL,'Scoped relationship','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,effective_); -- switches and parent rights policy are space facts
 IF actor_acts_for(requester_,effective_) OR delegation_grant_for(requester_,effective_) IS DISTINCT FROM NULL THEN
  RAISE EXCEPTION 'unrelated actors admitted'; END IF;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
  SELECT requester_,effective_,id,'{}',ROW(false,ARRAY['READ']::public.authz_privilege[],ARRAY[r],NULL)::public.authz_delegation_mask
  FROM attribute_type WHERE authz_masks_acting;
 PERFORM set_config('app.requester',requester_::text,true); PERFORM set_config('app.actor',requester_::text,true);
 IF delegation_grant_for(requester_,effective_) IS DISTINCT FROM
   ROW(false,ARRAY['READ']::public.authz_privilege[],ARRAY[r],NULL)::public.authz_delegation_mask
   OR actor_acts_for(requester_,effective_)
  THEN
  RAISE EXCEPTION 'scoped relationship widened agency or verdict'; END IF;
 -- no user suspension state; the inactive-effective step left.
 DELETE FROM entity_actor_attribute WHERE entity_id=requester_ AND actor_id=effective_;
 PERFORM set_config('app.requester',coalesce(saved_requester,''),true); PERFORM set_config('app.actor',coalesce(saved_actor,''),true);
 RAISE NOTICE 'ok explicit_delegation_relationship_liveness_and_revocation';
END $$;
DO $$ DECLARE graph_ jsonb; owner_ uuid; account_ uuid; root_ uuid; org_ uuid; request_ uuid;
BEGIN
 graph_:=create_user_graph(NULL,'reservation-count@example.test','Reservation','Count','Reservation count');
 owner_:=(graph_->>'user_id')::uuid; account_:=(graph_->>'account_id')::uuid;
 root_:=create_space_graph(platform_id(),NULL,'Reservation count','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,owner_); -- switches and parent rights policy are space facts
 org_:=create_entity_with_profile('organization',platform_id(),NULL,'Reservation organization',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO organization(id) VALUES(org_);
 request_:=public.create_membership_request(uuidv7(),root_,'membership_invitation',org_,NULL, -- no invitee argument
  ARRAY['member','lead']::public.authz_credential_role[],NULL,NULL,NULL,owner_,now(),NULL,false);
 IF membership_role_usage(root_,'lead','organization','actor_type',true)<>1 THEN
  RAISE EXCEPTION 'pending reservation was not counted'; END IF;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(org_,root_,'member'),(org_,root_,'lead');
 UPDATE membership_request SET state='accepting' WHERE id=request_;
 UPDATE membership_request SET state='accepted' WHERE id=request_;
 IF membership_role_usage(root_,'lead','organization','actor_type',true)<>1 THEN
  RAISE EXCEPTION 'accepted grant double counted its reservation'; END IF;
 RAISE NOTICE 'ok membership_role_usage_counts_accepted_reservation_once';
END $$;

DO $$ DECLARE resource_ uuid; org_ok boolean; service_ok boolean; user_ok boolean; pseudo_hit boolean; wildcard_hit boolean;
BEGIN
 resource_:=create_entity_with_profile('space',platform_id(),NULL,'Typed role inspection',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO space(id,account_id) VALUES(resource_,(SELECT id FROM account ORDER BY id LIMIT 1)); -- switches are facts
 SELECT bool_and((r.policy).principal_roles='{}' AND (r.policy).entry_modes='{invite}') FILTER (WHERE ((r.demand).actor_type).entity_type='organization'),
  bool_and((r.policy).entry_modes='{}') FILTER (WHERE ((r.demand).actor_type).entity_type='service_actor'),
  bool_and((r.policy).entry_modes='{join,apply,invite}') FILTER (WHERE ((r.demand).actor_type).entity_type='user'),
  count(*) FILTER (WHERE ((r.demand).actor_type).entity_type='anonymous')>0,
  count(*) FILTER (WHERE ((r.demand).actor_type).mode='any')>0
 INTO org_ok,service_ok,user_ok,pseudo_hit,wildcard_hit
 FROM public.authz_credential_role_selection(ARRAY(
  SELECT ROW(resource_,'member',s.selector)::public.authz_credential_role_key
  FROM (VALUES (ROW('exact','organization')::public.authz_actor_selector),
    (ROW('exact','service_actor')::public.authz_actor_selector),(ROW('exact','user')::public.authz_actor_selector),
    (ROW('exact','anonymous')::public.authz_actor_selector),(ROW('any',NULL)::public.authz_actor_selector)) s(selector)),false) r;
 IF org_ok IS NOT TRUE OR service_ok IS NOT TRUE OR user_ok IS NOT TRUE THEN
  RAISE EXCEPTION 'specific actor entry/agency overrides changed'; END IF;
 -- the pseudo actor is the anonymous type; the explicit audience viewer rule is gone with its credentials
 IF pseudo_hit THEN
  RAISE EXCEPTION 'pseudo actor wildcard admitted'; END IF;
 IF NOT wildcard_hit THEN
  RAISE EXCEPTION 'wildcard policy inspection lost'; END IF;
 RAISE NOTICE 'ok membership_typed_actor_entry_and_agency_declarations';
END $$;

-- The ordinary and agency modes share one selector, including its accumulated floor.
DO $$ DECLARE resource_ uuid; selector_ public.authz_actor_selector; mode_ boolean;
 member_key public.authz_credential_role_key; guest_key public.authz_credential_role_key;
 ordinary_ public.credential_allowed_role; agency_ public.credential_allowed_role;
BEGIN
 resource_:=create_entity_with_profile('space',platform_id(),NULL,'Role agency witness',p_created_by=>'00000000-0000-0000-0000-00000000000b');
 INSERT INTO space(id,account_id) VALUES(resource_,(SELECT id FROM account ORDER BY id LIMIT 1));
 member_key:=ROW(resource_,'member',ROW('exact','user')::public.authz_actor_selector);
 guest_key:=ROW(resource_,'guest-viewer',ROW('exact','user')::public.authz_actor_selector);
 BEGIN
  UPDATE entity_type_config SET credential_wildcard=false,authz_principal_roles='{member}' WHERE entity_type='user';
  UPDATE credential_allowed_role SET grant_privilege='GRANT',blocked_settings='{document_draft}'
  WHERE resource_type='space' AND resource_id IS NULL AND role::public.authz_relation='member'
    AND actor_type=ROW('exact','user')::public.authz_actor_selector;
  UPDATE credential_allowed_role SET principal_roles=NULL
  WHERE resource_type='space' AND resource_id IS NULL AND role::public.authz_relation='guest-viewer' AND (actor_type).mode='any';
  INSERT INTO credential_allowed_role(resource_type,resource_id,role,grant_privilege,blocked_settings,holder_floor,invitation_target_binding,direct_grant_new_holder)
  VALUES('space',resource_,'member','ASSIGN','{private_response}','immediate','none','never');
  SELECT (r.policy).* INTO STRICT ordinary_ FROM public.authz_credential_role_selection(ARRAY[member_key],false) r;
  SELECT (r.policy).* INTO STRICT agency_ FROM public.authz_credential_role_selection(ARRAY[member_key],true) r;
  IF ordinary_.grant_privilege IS DISTINCT FROM 'GRANT' OR ordinary_.blocked_settings IS DISTINCT FROM '{document_draft}'
   OR ordinary_.principal_roles IS DISTINCT FROM '{}'
   OR agency_.grant_privilege IS DISTINCT FROM 'ASSIGN' OR agency_.blocked_settings IS DISTINCT FROM '{document_draft,private_response}' THEN
   RAISE EXCEPTION 'role selection changed wildcard precedence or the cumulative floor'; END IF;
  IF EXISTS(SELECT FROM public.authz_credential_role_selection(ARRAY[guest_key],false))
   OR (SELECT (r.policy).principal_roles FROM public.authz_credential_role_selection(ARRAY[guest_key],true) r) IS DISTINCT FROM '{member}' THEN
   RAISE EXCEPTION 'role selection changed wildcard eligibility or inherited principal roles'; END IF;
  UPDATE entity_type_config SET credential_wildcard=true WHERE entity_type='user';
  SELECT (r.policy).* INTO STRICT ordinary_ FROM public.authz_credential_role_selection(ARRAY[member_key],false) r;
  IF ordinary_ IS DISTINCT FROM agency_ OR NOT EXISTS(SELECT FROM public.authz_credential_role_selection(ARRAY[guest_key],false)) THEN
   RAISE EXCEPTION 'ordinary role selection differs with wildcard eligibility enabled'; END IF;
  RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
 EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END;

 FOREACH selector_ IN ARRAY ARRAY[NULL::public.authz_actor_selector,ROW(NULL,NULL)::public.authz_actor_selector,
   ROW('any','user')::public.authz_actor_selector] LOOP
  BEGIN
   PERFORM FROM public.authz_credential_role_selection(ARRAY[ROW(resource_,'member',selector_)::public.authz_credential_role_key],true);
   RAISE EXCEPTION 'invalid role selector accepted';
  EXCEPTION WHEN SQLSTATE '22023' THEN NULL; END;
 END LOOP;
 FOREACH mode_ IN ARRAY ARRAY[false,true] LOOP
  IF NOT EXISTS(SELECT FROM public.authz_credential_role_selection(ARRAY[
   ROW(resource_,'member',ROW('any',NULL)::public.authz_actor_selector)::public.authz_credential_role_key],mode_) r
   WHERE ((r.policy).actor_type).mode='any' AND (r.policy).entry_modes='{invite}') THEN
   RAISE EXCEPTION 'wildcard-only lookup changed'; END IF;
  IF EXISTS(SELECT FROM public.authz_credential_role_selection(ARRAY[
   ROW(resource_,'member',ROW('exact','document')::public.authz_actor_selector)::public.authz_credential_role_key],mode_)) THEN
   RAISE EXCEPTION 'role selection admitted a non-actor type'; END IF;
 END LOOP;
 BEGIN
  PERFORM FROM public.authz_credential_role_selection(ARRAY[member_key],NULL);
  RAISE EXCEPTION 'null role selection mode accepted';
 EXCEPTION WHEN SQLSTATE '22023' THEN NULL; END;
 IF (SELECT pronargs-pronargdefaults FROM pg_proc
   WHERE oid='authz_credential_role_selection(authz_credential_role_key[],boolean,boolean)'::regprocedure) <> 2 THEN
  RAISE EXCEPTION 'role selection agency mode must be explicit'; END IF;
 RAISE NOTICE 'ok membership_role_selection_agency_and_invalid_input';
END $$;

DO $$ DECLARE effective_ uuid;
BEGIN
 effective_:=(create_user_graph(NULL,'request-mask-effective@example.test','Effective','Actor','Effective actor')->>'user_id')::uuid;
 BEGIN
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value)
   SELECT platform_id(),effective_,id,'{"all":true}' FROM attribute_type WHERE namespace='core' AND name='delegation_grant';
  RAISE EXCEPTION 'non-actor delegation carrier admitted';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 IF EXISTS(SELECT 1 FROM attribute_type t CROSS JOIN entity_type_config c
    WHERE t.namespace='core' AND t.name='delegation_grant' AND attribute_applies(t,c.entity_type,NULL) IS DISTINCT FROM c.is_actor) THEN
  RAISE EXCEPTION 'delegation applicability differs from actor declaration'; END IF;
 RAISE NOTICE 'ok request_delegation_carrier_placement_and_actor_applicability';
END $$;
-- FILE REFERENCES (fixed slots on the profile, the rest generic): a file in a profile slot (avatar, banner,
-- banner_wide, card) is read at the owner's face tier (READ_META), as legacy's READ_ABOUT -> profile -> visuals
-- (space.service.platform.roles.access.ts:209-232, profile.service.authorization.ts:98,112); every other occurrence keeps READ.
-- Anonymous holds READ_META but not READ on a private top-level space: it reads the slot files, not the attachment; the
-- owner (READ) reads all; a delegate masked to READ alone (READ_META refused) still reads all, READ proving every slot;
-- the occurrence check counts each slot through its own reference. file.owner_entity_id is the one owner the file read
-- permission reads: a file on an authorizing link without its owner has no owner and is
-- read once the writer sets its owner. A deleted file has no verdict, not even for its creator.
DO $$ DECLARE g jsonb; a uuid; s0 uuid; f uuid; v jsonb; w jsonb; o jsonb; m jsonb; mo jsonb; meta boolean; rd boolean;
 dmeta boolean; drd boolean; delegate_ uuid; creator_ uuid; link_role_ uuid; lf uuid; lo jsonb; sf_ uuid; staged jsonb;
 i int := 0; x record; other_owner_ uuid; other_file_ uuid; fk_ text;
 forum_ uuid:='00000000-0000-0000-0000-000000000005'; space_loc_ uuid:=uuidv7(); space_uri_ text:='mxc://core/'||space_loc_;
BEGIN
 g:=create_user_graph(NULL,'slot-owner@x','Slot','Owner','Slot Owner'); a:=(g->>'user_id')::uuid;
 PERFORM set_config('app.requester',a::text,true); PERFORM set_write_actor(a);
 s0:=create_space_graph(platform_id(),NULL,'Slot private root','{"allow_subspaces":true,"allow_callouts":true,"allow_guests":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,a);
 CREATE TEMP TABLE slot_files(slot text, file uuid) ON COMMIT DROP;
 FOR x IN SELECT * FROM unnest(ARRAY['avatar','banner','banner_wide','card','attachment']) t(slot) LOOP
  i:=i+1;
  INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256(('profile-slot-'||i)::bytea),gen_random_uuid()::text,1,true);
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
   VALUES(s0,sha256(('profile-slot-'||i)::bytea),'image/png',1,x.slot,a,jsonb_build_object('format','image/png','format_version',1)) RETURNING id INTO f;
  INSERT INTO slot_files VALUES(x.slot,f);
 END LOOP;
 -- as the app writes them: the slot reference and the file's owner in one transaction (the importer the same)
 UPDATE profile SET avatar_file_id=(SELECT file FROM slot_files WHERE slot='avatar'),banner_file_id=(SELECT file FROM slot_files WHERE slot='banner'),
  banner_wide_file_id=(SELECT file FROM slot_files WHERE slot='banner_wide'),card_file_id=(SELECT file FROM slot_files WHERE slot='card')
  WHERE entity_id=s0;
 UPDATE file SET owner_entity_id=s0 WHERE id IN (SELECT file FROM slot_files);
 BEGIN
  DELETE FROM file WHERE id=(SELECT file FROM slot_files WHERE slot='avatar');
  RAISE EXCEPTION 'profile avatar did not protect its file';
 EXCEPTION WHEN restrict_violation THEN NULL; END;
 RAISE NOTICE 'ok referenced_file_delete_refused';
 -- The platform forum and its category share a bucket, unlike a space and its room.
 other_owner_:=create_entity_with_profile('forum_category',forum_,NULL,'Attachment owner',p_created_by=>a);
 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 SELECT platform_id(),f.content_hash,f.mime,f.size,f.name,a,f.content_metadata
 FROM file f JOIN slot_files sf ON sf.file=f.id WHERE sf.slot='attachment' RETURNING id INTO other_file_;
 SELECT id INTO STRICT link_role_ FROM attribute_type WHERE kind='link_role' AND (link_behavior).authorizes_file ORDER BY name LIMIT 1;
 UPDATE file SET owner_entity_id=other_owner_ WHERE id=other_file_;
 INSERT INTO link(owner_entity_id,role,uri,file_id) VALUES(forum_,link_role_,'https://example.test/forum-attachment',other_file_);
 BEGIN
  DELETE FROM entity WHERE id=other_owner_;
  RAISE EXCEPTION 'file ownership did not protect its entity';
 EXCEPTION WHEN restrict_violation THEN
  GET STACKED DIAGNOSTICS fk_=CONSTRAINT_NAME;
  IF fk_<>'file_owner_entity_id_fkey' THEN RAISE; END IF;
 END;
 INSERT INTO link(id,owner_entity_id,role,uri,file_id)
 SELECT space_loc_,s0,public.link_protocol_role('mxc_avatar'),space_uri_,file FROM slot_files WHERE slot='avatar';
 PERFORM set_config('app.requester','00000000-0000-0000-0000-000000000008',true);
 PERFORM set_config('app.actor','00000000-0000-0000-0000-000000000008',true);
 SELECT bool_or(allowed) FILTER (WHERE privilege='READ_META'), bool_or(allowed) FILTER (WHERE privilege='READ') INTO meta, rd
  FROM public.authz_evaluate(ARRAY[ROW(s0,'READ_META'),ROW(s0,'READ')]::public.authz_demand[]);
 SELECT jsonb_object_agg(sf.slot,r.can_read) INTO v
  FROM public.authz_file_access(ARRAY(SELECT file FROM slot_files),false) q
  CROSS JOIN LATERAL unnest(q.accesses) r JOIN slot_files sf ON sf.file=r.id;
 SELECT jsonb_object_agg(sf.slot,jsonb_build_array(o.readable,o.owner_readable,o.matches)) INTO o
  FROM slot_files sf CROSS JOIN LATERAL public.authz_file_occurrence(sf.file,s0,sf.slot) o;
 IF (SELECT can_read FROM matrix_media_access('00000000-0000-0000-0000-000000000008',space_uri_))
   IS DISTINCT FROM true THEN RAISE EXCEPTION 'space avatar denied at READ_META'; END IF;
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT jsonb_object_agg(sf.slot,r.can_read) INTO w
  FROM public.authz_file_access(ARRAY(SELECT file FROM slot_files),false) q
  CROSS JOIN LATERAL unnest(q.accesses) r JOIN slot_files sf ON sf.file=r.id;
 creator_:=(create_user_graph(NULL,'slot-link-creator@x','Slot','Linker','Slot Linker')->>'user_id')::uuid;
 INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256('profile-slot-link-only'::bytea),gen_random_uuid()::text,1,true);
 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
  VALUES(s0,sha256('profile-slot-link-only'::bytea),'image/png',1,'link.png',creator_,jsonb_build_object('format','image/png','format_version',1))
  RETURNING id INTO lf;
 INSERT INTO link(owner_entity_id,role,uri,file_id) VALUES(s0,link_role_,'https://example.test/slot-link-only',lf);
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT jsonb_build_array((SELECT count(owner_entity_id) FROM file WHERE id=lf),q.readable,q.owner_readable,q.matches) INTO lo
  FROM public.authz_file_occurrence(lf,s0,'link') q;
 IF lo IS DISTINCT FROM '[0,false,true,1]'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: authorizing link without owner owners/readable/owner_readable/matches %',lo; END IF;
 UPDATE file SET owner_entity_id=s0 WHERE id=lf;
 SELECT jsonb_build_array((SELECT count(owner_entity_id) FROM file WHERE id=lf),q.readable,q.owner_readable,q.matches) INTO lo
  FROM public.authz_file_occurrence(lf,s0,'link') q;
 IF lo IS DISTINCT FROM '[1,true,true,1]'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: authorizing link with owner owners/readable/owner_readable/matches %',lo; END IF;
 INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256('profile-slot-staged'::bytea),gen_random_uuid()::text,1,true);
 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
  VALUES(s0,sha256('profile-slot-staged'::bytea),'image/png',1,'staged.png',a,jsonb_build_object('format','image/png','format_version',1))
  RETURNING id INTO sf_;
 SELECT jsonb_build_array((SELECT r.can_read FROM unnest(q.accesses) r WHERE r.id=sf_)) INTO staged
  FROM public.authz_file_access(ARRAY[sf_],false) q;
 DELETE FROM file WHERE id=sf_;
 SELECT staged||jsonb_build_array(COALESCE((SELECT r.can_read FROM unnest(q.accesses) r WHERE r.id=sf_),false),
  cardinality(q.accesses)) INTO staged
  FROM public.authz_file_access(ARRAY[sf_],false) q;
 IF staged IS DISTINCT FROM '[true,false,0]'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: creator staging read before/after deletion, verdict rows %',staged; END IF;
 delegate_:=(create_user_graph(NULL,'slot-delegate@x','Slot','Delegate','Slot Delegate')->>'user_id')::uuid;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
  SELECT delegate_,a,id,'{}',ROW(false,ARRAY['READ']::public.authz_privilege[],ARRAY[s0],NULL)::public.authz_delegation_mask
  FROM attribute_type WHERE authz_masks_acting;
 PERFORM set_config('app.requester',delegate_::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT bool_or(allowed) FILTER (WHERE privilege='READ_META'), bool_or(allowed) FILTER (WHERE privilege='READ') INTO dmeta, drd
  FROM public.authz_evaluate(ARRAY[ROW(s0,'READ_META'),ROW(s0,'READ')]::public.authz_demand[]);
 SELECT jsonb_object_agg(sf.slot,r.can_read) INTO m
  FROM public.authz_file_access(ARRAY(SELECT file FROM slot_files),false) q
  CROSS JOIN LATERAL unnest(q.accesses) r JOIN slot_files sf ON sf.file=r.id;
 SELECT jsonb_object_agg(sf.slot,jsonb_build_array(o.readable,o.owner_readable,o.matches)) INTO mo
  FROM slot_files sf CROSS JOIN LATERAL public.authz_file_occurrence(sf.file,s0,sf.slot) o;
 IF dmeta IS DISTINCT FROM false OR drd IS DISTINCT FROM true
  OR m IS DISTINCT FROM '{"avatar":true,"banner":true,"banner_wide":true,"card":true,"attachment":true}'::jsonb
  OR mo IS DISTINCT FROM '{"avatar":[true,true,1],"banner":[true,true,1],"banner_wide":[true,true,1],"card":[true,true,1],
   "attachment":[true,true,1]}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: READ-only delegate meta % read % files % occurrence %',dmeta,drd,m,mo; END IF;
 IF (SELECT can_read FROM matrix_media_access(a,space_uri_)) IS DISTINCT FROM false THEN
  RAISE EXCEPTION 'READ-only delegate bypassed the declared avatar field privilege'; END IF;
 UPDATE entity_actor_attribute SET authz_delegation_mask=ROW(false,ARRAY['READ']::public.authz_privilege[],ARRAY[other_owner_],NULL)
 WHERE entity_id=delegate_ AND actor_id=a AND authz_delegation_mask IS DISTINCT FROM NULL;
 SELECT jsonb_build_array(q.readable,q.owner_readable,q.matches) INTO lo
 FROM public.authz_file_occurrence(other_file_,forum_,'link') q;
 IF lo IS DISTINCT FROM '[true,false,1]'::jsonb THEN
  RAISE EXCEPTION 'file bytes must admit the other owner without admitting the selected occurrence, got %',lo; END IF;
 RAISE NOTICE 'ok file_bytes_any_owner_selected_occurrence_separate';
 -- The release as deleteFile does it: the reference cleared, then the row deleted.
 UPDATE link SET file_id=NULL WHERE file_id=other_file_;
 DELETE FROM file WHERE id=other_file_;
 DELETE FROM entity WHERE id=other_owner_;
 RAISE NOTICE 'ok referencing_entity_delete_refused_until_unlinked';
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT creator_,a,id,'{}',ROW(false,ARRAY['READ']::public.authz_privilege[],ARRAY[creator_],NULL)::public.authz_delegation_mask
 FROM attribute_type WHERE authz_masks_acting;
 PERFORM set_config('app.requester',creator_::text,true);
 IF EXISTS(SELECT FROM public.authz_evaluate(ARRAY[ROW(s0,'READ'),ROW(s0,'READ_META')]::public.authz_demand[]) WHERE allowed)
  OR (SELECT can_read FROM matrix_media_access(a,space_uri_)) IS DISTINCT FROM false THEN
  RAISE EXCEPTION 'space avatar exposed without READ or READ_META'; END IF;
 RAISE NOTICE 'ok matrix_space_avatar_read_meta_and_read_delegate';
 IF meta IS DISTINCT FROM true OR rd IS DISTINCT FROM false
  OR v IS DISTINCT FROM '{"avatar":true,"banner":true,"banner_wide":true,"card":true,"attachment":false}'::jsonb
  OR w IS DISTINCT FROM '{"avatar":true,"banner":true,"banner_wide":true,"card":true,"attachment":true}'::jsonb
  OR o IS DISTINCT FROM '{"avatar":[true,true,1],"banner":[true,true,1],"banner_wide":[true,true,1],"card":[true,true,1],
   "attachment":[false,false,1]}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: profile slots face tier meta % read % anonymous % owner % occurrence %',meta,rd,v,w,o; END IF;
 RAISE NOTICE 'ok profile_slots_read_at_face_tier';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- An account's licence (READ_LICENSE on the account) is read by
-- the license manager and by the account's own admins (a user's personal account; the creator-admin of an organisation's
-- account); an organisation associate and anonymous are refused, and the grant does not cascade below the account.
DO $$ DECLARE u jsonb; owner_ uuid; lm uuid; member_ uuid; g jsonb; oacc uuid; pack uuid; v jsonb := '{}'; x record;
BEGIN
 u:=create_user_graph(NULL,'lic-owner@x','Licence','Owner','Licence Owner'); owner_:=(u->>'user_id')::uuid;
 lm:=(create_user_graph(NULL,'lic-manager@x','Licence','Manager','Licence Manager')->>'user_id')::uuid;
 member_:=(create_user_graph(NULL,'lic-member@x','Licence','Member','Licence Member')->>'user_id')::uuid;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(lm,platform_id(),'license-manager');
 g:=create_organization('lic-org','Licence organization',p_created_by=>owner_); oacc:=(g->>'account_id')::uuid;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(member_,(g->>'organization_id')::uuid,'associate');
 pack:=create_entity_with_profile('innovation_pack',(u->>'account_id')::uuid,NULL,'Licence pack',p_created_by=>owner_);
 INSERT INTO innovation_pack(id) VALUES(pack);
 FOR x IN SELECT * FROM (VALUES ('manager',lm),('owner',owner_),('member',member_),
   ('anonymous','00000000-0000-0000-0000-000000000008'::uuid)) a(label,actor) LOOP
  PERFORM set_config('app.requester',x.actor::text,true); PERFORM set_config('app.actor',x.actor::text,true);
  SELECT v||jsonb_build_object(x.label,jsonb_build_array(
    bool_or(allowed) FILTER (WHERE target=(u->>'account_id')::uuid),bool_or(allowed) FILTER (WHERE target=oacc),
    bool_or(allowed) FILTER (WHERE target=pack))) INTO v
   FROM public.authz_evaluate(ARRAY[ROW((u->>'account_id')::uuid,'READ_LICENSE'),ROW(oacc,'READ_LICENSE'),
    ROW(pack,'READ_LICENSE')]::public.authz_demand[]);
 END LOOP;
 IF v IS DISTINCT FROM '{"manager":[true,true,false],"owner":[true,true,false],"member":[false,false,false],
   "anonymous":[false,false,false]}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: account licence readers personal/org account/pack %',v; END IF;
 RAISE NOTICE 'ok account_licence_read_by_manager_and_account_admins';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
-- A virtual contributor recipient (one contact setting for every actor kind): a registered sender may start a
-- conversation with a VC (its contact default any_registered, as legacy, which checks no non-user recipient); an anonymous
-- visitor may not; the VC's contact nobody withdraws it. The same question as for a user: CREATE_MESSAGE on the recipient.
DO $$ DECLARE a uuid; o uuid; v uuid; v1 jsonb; v2 jsonb; anon_ boolean;
BEGIN
 a:=(create_user_graph(NULL,'vc-contact-sender@x','VC','Sender','VC Sender')->>'user_id')::uuid;
 o:=(create_user_graph(NULL,'vc-contact-owner@x','VC','Owner','VC Owner')->>'user_id')::uuid;
 v:=(create_agent_graph((SELECT id FROM entity WHERE parent_id=o AND entity_type='account'),NULL,'Contact VC','generic','{}','none',
  p_created_by=>o)->>'agent_id')::uuid;
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT jsonb_object_agg(privilege,allowed) INTO v1 FROM public.authz_evaluate(ARRAY[ROW(v,'CREATE_MESSAGE')]::public.authz_demand[]);
 PERFORM set_config('app.requester','00000000-0000-0000-0000-000000000008',true);
 PERFORM set_config('app.actor','00000000-0000-0000-0000-000000000008',true);
 SELECT allowed INTO anon_ FROM public.authz_evaluate(ARRAY[ROW(v,'CREATE_MESSAGE')]::public.authz_demand[]);
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES(v,'virtual_contributor','contact',ROW('string',NULL,NULL,'nobody')::public.authz_scalar)
  ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value;
 PERFORM set_config('app.requester',a::text,true); PERFORM set_config('app.actor',a::text,true);
 SELECT jsonb_object_agg(privilege,allowed) INTO v2 FROM public.authz_evaluate(ARRAY[ROW(v,'CREATE_MESSAGE')]::public.authz_demand[]);
 IF v1 IS DISTINCT FROM '{"CREATE_MESSAGE":true}'::jsonb OR anon_ IS DISTINCT FROM false
  OR v2 IS DISTINCT FROM '{"CREATE_MESSAGE":false}'::jsonb THEN
  RAISE EXCEPTION 'assertion failed: VC contact any_registered % anonymous % nobody %',v1,anon_,v2; END IF;
 RAISE NOTICE 'ok contact_virtual_contributor_recipient';
 RAISE EXCEPTION 'rollback fixture' USING ERRCODE='P0099';
EXCEPTION WHEN SQLSTATE 'P0099' THEN NULL; END $$;
DO $$ DECLARE g jsonb; u uuid; a uuid; o uuid; vc uuid; svc uuid; root_ uuid; child_ uuid; made uuid; subject_ uuid; entry_ uuid; lead_ uuid;
BEGIN
 g:=create_user_graph(NULL,'entry-rule@example.test','Entry','Rule','Entry rule'); u:=(g->>'user_id')::uuid; a:=(g->>'account_id')::uuid;
 o:=create_entity_with_profile('organization',platform_id(),NULL,'Entry organization',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO organization(id) VALUES(o); -- required creator
 vc:=create_entity_with_profile('virtual_contributor',a,NULL,'Entry VC',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO agent(id,entity_type,kind,status) VALUES(vc,'virtual_contributor','vc','ready'); -- required creator
 svc:=create_entity_with_profile('service_actor',platform_id(),NULL,'Entry service',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO agent(id,entity_type,kind,status) VALUES(svc,'service_actor','service','ready'); -- required creator
 FOREACH subject_ IN ARRAY ARRAY[u,o,vc,svc] LOOP
  made:=create_space_graph(platform_id(),NULL,'Creator roles','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,subject_); -- switches and parent rights policy are space facts
  IF ARRAY(SELECT role FROM credential WHERE resource_id=made AND actor_id=subject_ ORDER BY role) IS DISTINCT FROM
   ARRAY(SELECT (r.demand).role FROM public.authz_credential_role_selection(ARRAY(
    SELECT ROW(made,role,ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
    FROM entity a CROSS JOIN unnest(ARRAY['member','lead','admin']::public.authz_credential_role[]) role
    WHERE a.id=subject_),false,false) r ORDER BY (r.demand).role) THEN
   RAISE EXCEPTION 'factory did not grant the declared creator roles'; END IF;
 END LOOP;
 RAISE NOTICE 'ok creator_roles_actor_generic';
 BEGIN
  UPDATE entity_type_config SET options=options-'creator_roles' WHERE entity_type='space';
  PERFORM create_space_graph(platform_id(),NULL,'Undeclared creator roles','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,u); -- switches and parent rights policy are space facts
  RAISE EXCEPTION 'missing creator role declaration admitted';
 EXCEPTION WHEN SQLSTATE 'AKR09' THEN NULL; END;
 root_:=create_space_graph(platform_id(),NULL,'Entry root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',a,platform_id()); child_:=create_space_graph(root_,NULL,'Entry child','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
 INSERT INTO credential(actor_id,resource_id,role,expires_at) VALUES(u,root_,'member',now()+interval '1 day') RETURNING id INTO entry_;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(u,root_,'lead') RETURNING id INTO lead_;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(svc,root_,'member');
 INSERT INTO credential(actor_id,resource_id,role) VALUES(u,child_,'member'),(u,child_,'admin');
 UPDATE credential SET expires_at=now()-interval '1 second' WHERE id=entry_;
 IF NOT EXISTS(SELECT FROM credential WHERE id=entry_ AND expires_at<now()) OR NOT EXISTS(SELECT FROM credential WHERE id=lead_) THEN RAISE EXCEPTION 'physical expiry rewrote retained entry/dependent rows'; END IF;
 UPDATE credential SET expires_at=NULL WHERE id=entry_;
 IF NOT EXISTS(SELECT FROM credential WHERE id=entry_ AND expires_at IS NULL) THEN RAISE EXCEPTION 'physical renewal lost entry row'; END IF;
 BEGIN
  INSERT INTO credential_allowed_role(resource_type,resource_id,role,actor_type,requires_entry_role,holder_floor,invitation_target_binding,direct_grant_new_holder) VALUES('space',root_,'audit-reader',ROW('exact','user')::public.authz_actor_selector,'lead','immediate','none','never');
  RAISE EXCEPTION 'non-entry prerequisite admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 BEGIN
  UPDATE credential_allowed_role SET requires_entry_role='member' WHERE resource_type='space' AND role::public.authz_relation='member' AND actor_type=ROW('exact','user')::public.authz_actor_selector;
  RAISE EXCEPTION 'recursive entry prerequisite admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 BEGIN
  UPDATE entity_type_config SET membership_entry_role='associate' WHERE entity_type='space';
  RAISE EXCEPTION 'entry declaration invalidated dependent rules';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok entry_rule_declaration_is_one_nonrecursive_level';
END $$;
-- An audit category declares its name, read metadata and pii_keys; actions, outcomes,
-- action rules and payload schemas stay in code and the audit/* payload-schema rows are not seeded.
ROLLBACK;



BEGIN;
DO $$
DECLARE actor_ uuid; account_ uuid; bucket_ uuid; file_ uuid; meta_ jsonb;
BEGIN
 actor_:=(create_user_graph('artifact-guard','artifact-guard@test.invalid','Artifact','Guard','Artifact Guard')->>'user_id')::uuid;
 SELECT id INTO account_ FROM entity WHERE parent_id=actor_ AND entity_type='account';
 bucket_:=create_space_graph(platform_id(),'artifact-guard-space','Artifacts','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,actor_); -- switches and parent rights policy are space facts
 INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256('artifact-guard-file'::bytea),gen_random_uuid()::text,1,true);
 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(bucket_,sha256('artifact-guard-file'::bytea),'APPLICATION/PDF',1,'artifact',actor_,jsonb_build_object('format',lower('APPLICATION/PDF'),'format_version',1)) RETURNING id INTO file_;
 IF (SELECT content_metadata FROM file WHERE id=file_)<> '{"format":"application/pdf","format_version":1}'::jsonb
   THEN RAISE EXCEPTION 'file artifact defaults missing'; END IF;
 IF NOT artifact_format_valid('{"format":"image/svg+xml","format_version":1}')
   OR artifact_format_valid('{"format":"image/svg+xml","format_version":1.5}')
   OR artifact_format_valid('{"format":"image/svg+xml","format_version":0}')
   OR artifact_format_valid('{"format":"image/svg+xml"}') THEN RAISE EXCEPTION 'artifact format grammar widened or narrowed'; END IF;
 FOR meta_ IN SELECT value FROM jsonb_array_elements('[{"format":"yjs","format_version":1},{"format":"application/pdf","format_version":2}]') LOOP
  INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by)
  SELECT bucket_id,content_hash,mime,size,name,meta_,created_by FROM file WHERE id=file_;
 END LOOP;
 IF (SELECT count(*) FROM file WHERE bucket_id=bucket_)<>3 THEN RAISE EXCEPTION 'equal bytes collapsed logical files'; END IF;
 RAISE NOTICE 'ok file_artifact_independent_rows_and_grammar';
END $$;
ROLLBACK;


BEGIN;
DO $$
DECLARE actor_ uuid; file_ uuid;
 hash_ bytea:=sha256('numeric-format-version-guard'::bytea); version_ numeric;
BEGIN
 actor_:=(create_user_graph('numeric-version','numeric-version@test.invalid','Numeric','Version','Numeric Version')->>'user_id')::uuid;
 PERFORM set_config('app.actor',actor_::text,true);
 PERFORM set_config('app.requester',actor_::text,true);
 INSERT INTO blob(content_hash,name,size,committed) VALUES(hash_,gen_random_uuid()::text,1,true);
 FOREACH version_ IN ARRAY ARRAY[1.0::numeric,2147483648::numeric] LOOP
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
  VALUES(actor_,hash_,'image/png',1,'Numeric',actor_,
    jsonb_build_object('format','image/png','format_version',version_)) RETURNING id INTO file_;
  IF (SELECT content_metadata->'format_version' FROM file WHERE id=file_) IS DISTINCT FROM to_jsonb(version_)
  THEN RAISE EXCEPTION 'stored numeric format version changed %',version_; END IF;
 END LOOP;
 BEGIN
  INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
  VALUES(actor_,hash_,'image/png',1,'Numeric',actor_,jsonb_build_object('format','image/png','format_version',1.5));
  RAISE EXCEPTION 'fractional artifact version accepted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok numeric_format_version_storage_and_fraction_rejection';
END $$;
ROLLBACK;


BEGIN;
DO $$ DECLARE target_ uuid:=uuidv7(); BEGIN
 IF blueprint_portable_value(jsonb_build_object('target',target_),'[{"path":"target","kind":"external"}]',true)
      IS DISTINCT FROM jsonb_build_object('target',target_) THEN RAISE EXCEPTION 'declared external attribute not retained'; END IF;
 RAISE NOTICE 'ok blueprint_external_reference_declaration';
END $$;
ROLLBACK;

BEGIN;
DO $$ DECLARE a jsonb; u uuid; account_ uuid; s uuid; t uuid; body uuid; d uuid; c uuid; v uuid; stage_ uuid;
  other_v uuid; other_stage uuid; copy_catalog uuid; forbidden public.authz_entity_type; receipt jsonb;
BEGIN
  a:=create_user_graph('template-model','template-model@x','Template','Owner','Template Owner');
  u:=(a->>'user_id')::uuid; account_:=(a->>'account_id')::uuid;
  s:=create_space_graph(platform_id(),'template-model-space','Template scope','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,u); -- switches and parent rights policy are space facts
  t:=uuidv7();
  INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES(t,'template',s,u);
  INSERT INTO profile(entity_id,entity_type,display_name) VALUES(t,'template','Space template');
  INSERT INTO template(id,kind,settings) VALUES(t,'space','{"level":1}');
  BEGIN
    PERFORM create_space_graph(t,NULL,'Hosted authoring body','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,platform_id()); -- switches and parent rights policy are space facts
    SET CONSTRAINTS space_hosting IMMEDIATE;
    RAISE EXCEPTION 'authoring factory accepted hosting account';
  EXCEPTION WHEN SQLSTATE 'AKM01' THEN RAISE NOTICE 'ok template_hosting_constraint_refuses_account'; END;
  IF NOT authoring(t) OR template_ready(t) THEN RAISE EXCEPTION 'catalog boundary or missing root readiness'; END IF;
  body:=create_space_graph(t,'body','Body','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,u); -- switches and parent rights policy are space facts
  IF NOT authoring(body) OR authoring_scope(body)<>t OR NOT template_ready(t)
    OR EXISTS(SELECT 1 FROM credential WHERE resource_id=body)
    OR (SELECT account_id IS NOT NULL FROM space WHERE id=body)
    OR entity_bucket(body)<>body THEN RAISE EXCEPTION 'authoring construction leaked live state'; END IF;
  BEGIN UPDATE template SET kind='post' WHERE id=t;
    RAISE EXCEPTION 'catalog kind changed against existing body';
  EXCEPTION WHEN SQLSTATE 'AKM05' THEN RAISE NOTICE 'ok template_kind_with_body_pinned'; END;
  BEGIN
    INSERT INTO credential(actor_id,resource_id,role) VALUES(u,body,'admin');
    RAISE EXCEPTION 'authoring mint accepted';
  EXCEPTION WHEN SQLSTATE 'AKM01' THEN NULL; END;
  BEGIN
    INSERT INTO entity(entity_type,parent_id,created_by) VALUES('room',body,'00000000-0000-0000-0000-00000000000b'); -- required creator
    RAISE EXCEPTION 'authoring room accepted';
  EXCEPTION WHEN SQLSTATE 'AKM01' THEN NULL; END;
  -- share_link, conversation and audience are gone; the offer (membership_request), the anonymous actor and the account stay out of templates
  FOREACH forbidden IN ARRAY ARRAY['membership_request','anonymous','account']::public.authz_entity_type[] LOOP
    BEGIN
      INSERT INTO entity(entity_type,parent_id,created_by) VALUES(forbidden,body,'00000000-0000-0000-0000-00000000000b'); -- required creator
      RAISE EXCEPTION 'authoring % accepted',forbidden;
    EXCEPTION WHEN SQLSTATE 'AKM01' THEN NULL; END;
  END LOOP;
  copy_catalog:=create_entity_with_profile('template',s,NULL,'Other template',NULL,NULL,u);
  INSERT INTO template(id,kind) VALUES(copy_catalog,'space');
  BEGIN UPDATE entity SET parent_id=copy_catalog WHERE id=body;
    RAISE EXCEPTION 'cross-template body move accepted';
  EXCEPTION WHEN SQLSTATE 'AKM04' THEN NULL; END;

  BEGIN
    UPDATE entity SET parent_id=s WHERE id=body;
    RAISE EXCEPTION 'authoring-to-live move accepted';
  EXCEPTION WHEN SQLSTATE 'AKM04' THEN NULL; END;
  c:=create_space_graph(s,NULL,'Live child','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,u); -- switches and parent rights policy are space facts
  BEGIN
    copy_catalog:=create_entity_with_profile('template',c,NULL,'Invalid nested scope',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
    INSERT INTO template(id,kind) VALUES(copy_catalog,'response_default');
    RAISE EXCEPTION 'template under live subspace accepted';
  EXCEPTION WHEN SQLSTATE 'AKM05' THEN RAISE NOTICE 'ok template_subspace_scope_rejected'; END;
  copy_catalog:=create_entity_with_profile('template',platform_id(),'template-model-space','Platform catalog',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
  INSERT INTO template(id,kind) VALUES(copy_catalog,'response_default');
  IF (SELECT parent_id FROM entity WHERE id=copy_catalog) IS DISTINCT FROM platform_id() THEN
    RAISE EXCEPTION 'authoring catalog entered root handle namespace'; END IF;

  RAISE NOTICE 'ok template_handle_parent_is_catalog_owner';
  BEGIN
    UPDATE entity SET parent_id=body WHERE id=c;
    RAISE EXCEPTION 'live-to-authoring move accepted';
  EXCEPTION WHEN SQLSTATE 'AKM04' THEN NULL; END;
  RAISE NOTICE 'ok template_construction_and_move_boundary';
  IF EXISTS(SELECT 1 FROM entity_subtree(t) x JOIN credential cr ON cr.resource_id=x.id) THEN
    RAISE EXCEPTION 'authoring construction minted credential'; END IF;
  d:=create_entity_with_profile('document',body,NULL,'Body doc',NULL,NULL,u,'richtext');
  INSERT INTO document(id,doc_type) VALUES(d,'richtext');
  IF template_ready(t) THEN RAISE EXCEPTION 'uninitialized body reported ready'; END IF;
  -- template_seed and its install lifecycle are gone (the bootstrap re-creates an emptied slot).
  UPDATE document SET content_version=1 WHERE id=d;
  IF NOT template_ready(t) THEN RAISE EXCEPTION 'initialized body not ready'; END IF;
  RAISE NOTICE 'ok template_construction_and_readiness';
  BEGIN INSERT INTO template_default(owner_entity_id,slot) VALUES(s,'undeclared-slot');
    RAISE EXCEPTION 'unknown default slot accepted';
  EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok template_default_slot_fk'; END;
  BEGIN INSERT INTO template_default(owner_entity_id,slot) VALUES(platform_id(),'subspace_default');
    RAISE EXCEPTION 'wrong default owner type accepted';
  EXCEPTION WHEN SQLSTATE 'AKM06' THEN RAISE NOTICE 'ok template_default_owner_type'; END;
  -- the stage slot left template_slot; a stage default is a stage_template_default row
  BEGIN INSERT INTO template_default(owner_entity_id,slot) VALUES(s,'stage');
    RAISE EXCEPTION 'stage default without stage accepted';
  EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok template_default_requires_stage'; END;
  copy_catalog:=create_entity_with_profile('template',s,NULL,'Level probe',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
  INSERT INTO template(id,kind,settings) VALUES(copy_catalog,'space','{"level":0}');
  INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(s,'subspace_default',copy_catalog);
  RAISE NOTICE 'ok template_default_subspace_level_zero';
  BEGIN INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(platform_id(),'space_l0',t);
    RAISE EXCEPTION 'level-one root default accepted';
  EXCEPTION WHEN SQLSTATE 'AKM06' THEN RAISE NOTICE 'ok template_default_level'; END;
  INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(platform_id(),'space_l0',copy_catalog);
  BEGIN UPDATE template SET settings='{"level":1}' WHERE id=copy_catalog;
    RAISE EXCEPTION 'bound root default changed level';
  EXCEPTION WHEN SQLSTATE 'AKM06' THEN RAISE NOTICE 'ok template_default_level_drift'; END;
  DELETE FROM template_default WHERE owner_entity_id=platform_id() AND slot='space_l0';
  UPDATE template SET settings='{}' WHERE id=copy_catalog;
  BEGIN INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(platform_id(),'space_l0',copy_catalog);
    RAISE EXCEPTION 'missing-level root default accepted';
  EXCEPTION WHEN SQLSTATE 'AKM06' THEN RAISE NOTICE 'ok template_default_level_missing'; END;
  UPDATE template SET settings='{"level":2}' WHERE id=copy_catalog;
  BEGIN INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(platform_id(),'space_l0',copy_catalog);
    RAISE EXCEPTION 'level-two root default accepted';
  EXCEPTION WHEN SQLSTATE 'AKM06' THEN RAISE NOTICE 'ok template_default_level_high'; END;
  BEGIN UPDATE template SET kind='post' WHERE id=copy_catalog;
    RAISE EXCEPTION 'bound empty catalog changed kind';
  EXCEPTION WHEN SQLSTATE 'AKM06' THEN RAISE NOTICE 'ok template_default_kind_drift'; END;
  DELETE FROM template_default WHERE template_id=copy_catalog;

  INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(s,'subspace_default',t);
  UPDATE template_default SET template_id=NULL WHERE owner_entity_id=s;
  IF NOT EXISTS(SELECT 1 FROM template_default WHERE owner_entity_id=s AND template_id IS NULL) THEN
    RAISE EXCEPTION 'explicit-none binding lost'; END IF;
  INSERT INTO choice_set(attribute_type_id,owner_entity_id)
    SELECT id,s FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id INTO v;
  INSERT INTO choice(choice_set_id,value) VALUES(v,'Stage') RETURNING id INTO stage_;
  INSERT INTO choice_set(attribute_type_id,owner_entity_id)
    SELECT id,c FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id INTO other_v;
  INSERT INTO choice(choice_set_id,value) VALUES(other_v,'Other') RETURNING id INTO other_stage;
  -- the slot/stage guard left with template_default.stage_id; the stage default is a plain FK pair
  INSERT INTO stage_template_default(stage_id,template_id) VALUES(stage_,t);
  BEGIN INSERT INTO stage_template_default(stage_id,template_id) VALUES(stage_,t);
    RAISE EXCEPTION 'second default for one stage accepted';
  EXCEPTION WHEN unique_violation THEN NULL; END;
  DELETE FROM choice WHERE id=stage_;
  IF EXISTS(SELECT FROM stage_template_default WHERE stage_id=stage_) THEN RAISE EXCEPTION 'stage default outlived its stage'; END IF;
  BEGIN
    INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(c,'subspace_default',t);
    RAISE EXCEPTION 'subspace accepted L0 default slot';
  EXCEPTION WHEN SQLSTATE 'AKM06' THEN NULL; END;
  UPDATE template_default SET template_id=t WHERE owner_entity_id=s;
  BEGIN
    DELETE FROM entity WHERE id=t;
    RAISE EXCEPTION 'bound template deleted without explicit clearing';
  EXCEPTION WHEN foreign_key_violation THEN NULL; END;
  RAISE NOTICE 'ok template_defaults_typed_and_deletion_blocked';
  UPDATE template_default SET template_id=NULL WHERE owner_entity_id=s;
  UPDATE template_default SET template_id=NULL WHERE template_id=t;
  DELETE FROM template WHERE id=t;
  IF EXISTS(SELECT FROM entity WHERE id=t) THEN RAISE EXCEPTION 'template spine survived specialization deletion'; END IF;
  RAISE NOTICE 'ok template_specialization_delete_propagates';
  t:=create_entity_with_profile('template',s,NULL,'Text template',NULL,NULL,u);
  INSERT INTO template(id,kind) VALUES(t,'response_default');
  IF NOT template_ready(t) THEN RAISE EXCEPTION 'document-free template never ready'; END IF;
  BEGIN
    INSERT INTO entity(entity_type,parent_id,created_by) VALUES('post',t,'00000000-0000-0000-0000-00000000000b'); -- required creator
    RAISE EXCEPTION 'section template accepted a body root';
  EXCEPTION WHEN SQLSTATE 'AKM05' THEN NULL; END;
  RAISE NOTICE 'ok template_section_body_shape';
  BEGIN
    UPDATE attribute_type SET options=jsonb_set(options,'{bindings}','{"fixture":{"class":"command"}}')
      WHERE namespace='collab' AND name='seed.v1';
    RAISE EXCEPTION 'undeclared effect class accepted';
  EXCEPTION WHEN SQLSTATE 'AKM07' THEN NULL; END;
  UPDATE attribute_type SET options=jsonb_set(options,'{bindings}',
    '{"a":{"template_scope":"construction"},"b":{"template_scope":"product"}}')
    WHERE namespace='collab' AND name='seed.v1';
  RAISE NOTICE 'ok template_effect_binding_not_event_class';
END $$;
ROLLBACK;



BEGIN;
DO $$
DECLARE actions jsonb;
BEGIN
 SELECT options->'document_types' INTO actions FROM entity_type_config WHERE entity_type='document';
 IF actions#>'{pdf,session_actions}' IS DISTINCT FROM '{"view":"view_comment"}'::jsonb
 OR EXISTS(SELECT 1 FROM jsonb_each(actions) x WHERE x.value->>'engine'='wopi'
   AND x.key<>'pdf' AND x.value->'session_actions' IS DISTINCT FROM '{"edit":"edit","view":"view"}'::jsonb)
 OR EXISTS(SELECT 1 FROM jsonb_each(actions) x WHERE x.value->>'engine'='yjs' AND x.value ? 'session_actions') THEN
   RAISE EXCEPTION 'document session actions differ from engine declarations';
 END IF;
 IF EXISTS(SELECT 1 FROM jsonb_each(actions) x
   WHERE jsonb_typeof(x.value->'writable') IS DISTINCT FROM 'boolean')
 OR actions#>'{excalidraw,writable}' IS DISTINCT FROM 'true'::jsonb
 OR actions#>'{richtext,writable}' IS DISTINCT FROM 'true'::jsonb THEN
   RAISE EXCEPTION 'every document type must declare writable; Yjs types are editable';
 END IF;
 RAISE NOTICE 'ok document_writable_declared';
 RAISE NOTICE 'ok document_session_actions_declared';
END $$;
ROLLBACK;

BEGIN;
DO $$ DECLARE t uuid; g jsonb; actor_ uuid; guest_ uuid; p uuid:=platform_id();
BEGIN
 PERFORM set_write_actor('00000000-0000-0000-0000-00000000000b');
 g:=create_user_graph(NULL,'keyed-state@example.test','Keyed','State','Keyed state'); actor_:=(g->>'user_id')::uuid;
 guest_:=create_guest_graph('Keyed guest','keyed-state-probe',now()+interval '1 day');
 INSERT INTO attribute_type(namespace,name,kind,allowed_entity_types,options)
 VALUES('core','keyed_state_probe','actor_state','{platform}','{}') RETURNING id INTO t;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value) VALUES(p,actor_,t,'{"singleton":true}');
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value) VALUES(p,actor_,t,'{"updated":true}')
 ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET value=EXCLUDED.value;
 IF (SELECT count(*) FROM entity_actor_attribute WHERE entity_id=p AND actor_id=actor_ AND attribute_type_id=t AND state_key='')<>1
  OR (SELECT value FROM entity_actor_attribute WHERE entity_id=p AND actor_id=actor_ AND attribute_type_id=t AND state_key='')<>'{"updated":true}'::jsonb THEN
  RAISE EXCEPTION 'singleton actor state upsert changed'; END IF;
 BEGIN
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(p,actor_,t,'device-a','{}');
  RAISE EXCEPTION 'unkeyed declaration accepted a key';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 BEGIN
  UPDATE entity_actor_attribute SET state_key='device-a' WHERE entity_id=p AND actor_id=actor_ AND attribute_type_id=t;
  RAISE EXCEPTION 'unkeyed declaration accepted a key update';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 UPDATE attribute_type SET options='{"keyed":true}' WHERE id=t;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 VALUES(p,actor_,t,'device-a','{"owner":"actor"}'),(p,guest_,t,'device-a','{"owner":"guest"}'),(p,guest_,t,'device-b','{"owner":"guest"}');
 BEGIN
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(p,actor_,t,'device-a','{}');
  RAISE EXCEPTION 'duplicate keyed state admitted';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 RAISE NOTICE 'ok keyed_actor_state_declaration_identity';
END $$;
DO $$ DECLARE t uuid; actor_ uuid; other_ uuid; g jsonb; connection_ text:=uuidv7()::text;
 value_ jsonb:='{"protocol":"classic","device":"device-a","client_conn_id":"","rooms":[]}';
BEGIN
 g:=create_user_graph(NULL,'self-keyed-owner@example.test','Self','Owner','Self owner'); actor_:=(g->>'user_id')::uuid;
 g:=create_user_graph(NULL,'self-keyed-other@example.test','Other','Actor','Other actor'); other_:=(g->>'user_id')::uuid;
 FOR t,value_ IN
  SELECT id,CASE name WHEN 'room_tags' THEN '{"tags":{"m.favourite":{"order":0.5},"m.lowpriority":{}}}'::jsonb ELSE value_ END
  FROM attribute_type WHERE namespace='native' AND name IN ('sync_delivery','room_tags')
    AND kind='actor_state' AND actor_only AND read_privilege IS NULL AND options @> '{"internal":true,"keyed":true,"self_keyed":true}'
  ORDER BY name DESC
 LOOP
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 VALUES(actor_,actor_,t,connection_,value_);
 BEGIN
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(actor_,other_,t,connection_,value_);
  RAISE EXCEPTION 'self-keyed declaration accepted another actor';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 BEGIN
  UPDATE entity_actor_attribute SET actor_id=other_ WHERE entity_id=actor_ AND attribute_type_id=t;
  RAISE EXCEPTION 'actor-only update bypassed self-keyed declaration';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 IF (SELECT count(*) FROM entity_actor_attribute WHERE entity_id=actor_ AND attribute_type_id=t)<>1
    OR NOT EXISTS(SELECT 1 FROM entity_actor_attribute WHERE entity_id=actor_ AND actor_id=actor_ AND attribute_type_id=t) THEN
  RAISE EXCEPTION 'self-keyed state identity changed after refused write'; END IF;
 END LOOP;
 IF (SELECT count(*) FROM entity_actor_attribute e JOIN attribute_type a ON a.id=e.attribute_type_id
     WHERE e.entity_id=actor_ AND a.namespace='native' AND a.name IN ('sync_delivery','room_tags'))<>2 THEN
  RAISE EXCEPTION 'private actor state declaration missing'; END IF;
 RAISE NOTICE 'ok self_keyed_actor_state_insert_and_actor_update';
END $$;
DO $$ DECLARE t uuid; invalid_ jsonb; constraint_ text;
BEGIN
 INSERT INTO attribute_type(namespace,name,kind,allowed_entity_types,options)
 VALUES('core','parking_policy_probe','actor_state','{}','{}') RETURNING id INTO t;
 UPDATE attribute_type SET options='{"parking":{"retain":true,"patch":{"state":"revoked"}}}' WHERE id=t;
 UPDATE attribute_type SET options='{"parking":{"retain":false,"patch":{}}}' WHERE id=t;
 FOREACH invalid_ IN ARRAY ARRAY['null'::jsonb,'[]'::jsonb,'{}'::jsonb,
   '{"retain":true}'::jsonb,'{"patch":{}}'::jsonb,'{"retain":"true","patch":{}}'::jsonb,
   '{"retain":true,"patch":null}'::jsonb,'{"retain":true,"patch":[]}'::jsonb,
   '{"retain":true,"patch":{},"unknown":true}'::jsonb] LOOP
  BEGIN
   UPDATE attribute_type SET options=jsonb_build_object('parking',invalid_) WHERE id=t;
   RAISE EXCEPTION 'malformed parking policy accepted: %',invalid_;
  EXCEPTION WHEN check_violation THEN
   GET STACKED DIAGNOSTICS constraint_=CONSTRAINT_NAME;
   IF constraint_<>'ck_attribute_parking_policy' THEN RAISE; END IF;
  END;
 END LOOP;
 BEGIN
  INSERT INTO attribute_type(namespace,name,kind,allowed_entity_types,options)
  VALUES('core','parking_policy_bad_insert','actor_state','{}','{"parking":{"retain":true,"patch":[]}}');
  RAISE EXCEPTION 'malformed parking policy inserted';
 EXCEPTION WHEN check_violation THEN
  GET STACKED DIAGNOSTICS constraint_=CONSTRAINT_NAME;
  IF constraint_<>'ck_attribute_parking_policy' THEN RAISE; END IF;
 END;
 RAISE NOTICE 'ok parking_policy_shape_insert_update';
END $$;
DO $$
DECLARE t uuid; other_t uuid; actor_ uuid; value_ jsonb; policy_ jsonb; field_ text; bad_ jsonb;
BEGIN
 actor_:=(create_user_graph(NULL,'lifecycle-owner@example.test','Life','Cycle','Lifecycle owner')->>'user_id')::uuid;
 policy_:='{"immutable":["requester","provider_subject","consent_request_id","client_id","bound_at"],"transitions":{"claiming":["live","revoked"],"live":["revoked"],"revoked":[]},"deletable":false}';
 INSERT INTO attribute_type(namespace,name,kind,options) VALUES('core','lifecycle_probe','actor_state',
  jsonb_build_object('keyed',true,'self_keyed',true,'lifecycle',policy_)) RETURNING id INTO t;
 INSERT INTO attribute_type(namespace,name,kind,options) VALUES('core','lifecycle_escape','actor_state','{"keyed":true}') RETURNING id INTO other_t;
 value_:=jsonb_build_object('state','claiming','requester',actor_,'provider_subject',uuidv7(),
  'consent_request_id',uuidv7(),'client_id','client','bound_at',now());
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(actor_,actor_,t,'device',value_);
 FOREACH field_ IN ARRAY ARRAY['requester','provider_subject','consent_request_id','client_id','bound_at'] LOOP
  BEGIN
   UPDATE entity_actor_attribute SET value=jsonb_set(jsonb_set(value,ARRAY[field_],'"changed"'),'{state}','"live"') WHERE attribute_type_id=t;
   RAISE EXCEPTION 'immutable lifecycle field changed: %',field_;
  EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 END LOOP;
 BEGIN UPDATE entity_actor_attribute SET attribute_type_id=other_t WHERE attribute_type_id=t;
  RAISE EXCEPTION 'lifecycle escaped through type change';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 BEGIN UPDATE entity_actor_attribute SET state_key='new-device' WHERE attribute_type_id=t;
  RAISE EXCEPTION 'lifecycle escaped through key change';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 UPDATE entity_actor_attribute SET value=jsonb_set(value,'{state}','"live"') WHERE attribute_type_id=t;
 BEGIN UPDATE entity_actor_attribute SET value=jsonb_set(value,'{state}','"claiming"') WHERE attribute_type_id=t;
  RAISE EXCEPTION 'live actor state regressed to claiming';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 UPDATE entity_actor_attribute SET value=value||'{"state":"revoked"}' WHERE attribute_type_id=t;
 UPDATE entity_actor_attribute SET value=value||'{"state":"revoked"}' WHERE attribute_type_id=t;
 BEGIN UPDATE entity_actor_attribute SET value=jsonb_set(value,'{state}','"live"') WHERE attribute_type_id=t;
  RAISE EXCEPTION 'revoked actor state revived';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 BEGIN DELETE FROM entity_actor_attribute WHERE attribute_type_id=t;
  RAISE EXCEPTION 'terminal actor state deleted';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 IF (SELECT value FROM entity_actor_attribute WHERE attribute_type_id=t) IS DISTINCT FROM value_||'{"state":"revoked"}'::jsonb THEN
  RAISE EXCEPTION 'terminal family changed on replay'; END IF;
 BEGIN INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(actor_,actor_,t,'invalid','{"state":"unknown"}');
  RAISE EXCEPTION 'undeclared lifecycle state inserted';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(actor_,actor_,other_t,'ordinary','{}');
 DELETE FROM entity_actor_attribute WHERE attribute_type_id=other_t;
 UPDATE attribute_type SET options=jsonb_set(options,'{lifecycle,deletable}','true') WHERE id=t;
 DELETE FROM entity_actor_attribute WHERE attribute_type_id=t;
 FOREACH bad_ IN ARRAY ARRAY['null'::jsonb,'{}','[]',
  '{"immutable":null,"transitions":{"a":[]},"deletable":false}',
  '{"immutable":[1],"transitions":{"a":[]},"deletable":false}',
  '{"immutable":[],"transitions":{"a":true},"deletable":false}',
  '{"immutable":[],"transitions":{"a":[1]},"deletable":false}',
  '{"immutable":[],"transitions":{},"deletable":false}',
  '{"immutable":[],"transitions":{"a":[]},"deletable":"false"}',
  '{"immutable":[],"transitions":{"a":[]},"deletable":false,"extra":1}'] LOOP
  BEGIN UPDATE attribute_type SET options=jsonb_build_object('lifecycle',bad_) WHERE id=t;
   RAISE EXCEPTION 'malformed lifecycle declaration admitted: %',bad_;
  EXCEPTION WHEN check_violation THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok actor_state_lifecycle_immutable_terminal_replay_and_declaration';
END $$;
DO $$
DECLARE a uuid; b uuid; t uuid; v jsonb;
BEGIN
 PERFORM set_write_actor('00000000-0000-0000-0000-00000000000b');
 a:=(create_user_graph(NULL,'device-effective@example.test','Device','Effective','Device effective')->>'user_id')::uuid;
 b:=(create_user_graph(NULL,'device-requester@example.test','Device','Requester','Device requester')->>'user_id')::uuid;
 SELECT id INTO STRICT t FROM attribute_type WHERE namespace='core' AND name='matrix_device';
 v:=jsonb_build_object('requester',b,'provider_subject',uuidv7(),'consent_request_id',uuidv7(),
   'client_id','device-client','state','claiming','bound_at',now());
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 VALUES(a,a,t,'device-a',v),(a,a,t,'device-b',v),(b,b,t,'device-a',v);
 BEGIN
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
  VALUES(a,a,t,'device-a',v || jsonb_build_object('requester',a,'consent_request_id',uuidv7()));
  RAISE EXCEPTION 'a second requester bypassed effective/device uniqueness';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 BEGIN
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(a,b,t,'device-a',v);
  RAISE EXCEPTION 'different actor column bypassed device uniqueness';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 BEGIN
  UPDATE entity_actor_attribute SET actor_id=b WHERE entity_id=a AND actor_id=a AND attribute_type_id=t AND state_key='device-a';
  RAISE EXCEPTION 'actor-only update bypassed device self-keying';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 IF (SELECT count(*) FROM entity_actor_attribute WHERE attribute_type_id=t AND entity_id IN(a,b))<>3 THEN
  RAISE EXCEPTION 'independent device keys or effective actors collapsed'; END IF;
 RAISE NOTICE 'ok matrix_device_effective_key_serializes_requesters';
END $$;
ROLLBACK;
BEGIN;
DO $$
DECLARE a uuid; t uuid;
 family_ uuid:=uuidv7(); other_ uuid:=uuidv7(); state_ text; check_device_ text; guc_ text;
BEGIN
 a:=(create_user_graph(NULL,'device-verdict@example.test','Device','Verdict','Device verdict')->>'user_id')::uuid;
 BEGIN PERFORM message_assert_device_binding(); RAISE EXCEPTION 'assertion without a bound message identity admitted';
 EXCEPTION WHEN SQLSTATE 'AKX02' THEN RAISE NOTICE 'ok matrix_device_assertion_requires_binding'; END;
 PERFORM set_write_actor(a);
 PERFORM set_config('app.requester',a::text,true);
 SELECT id INTO STRICT t FROM attribute_type WHERE namespace='core' AND name='matrix_device';
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 VALUES(a,a,t,'verified-device',jsonb_build_object('requester',a,'provider_subject',uuidv7(),'consent_request_id',family_,
  'client_id','verified-client','state','live','bound_at',now()));
 PERFORM set_config('app.message_transport','matrix',true);
 PERFORM set_config('app.message_device','verified-device',true),
  set_config('app.message_client_id','verified-client',true),
  set_config('app.message_consent_request_id',family_::text,true);
 PERFORM message_assert_device_binding();
 FOREACH guc_ IN ARRAY ARRAY['app.actor','app.message_device','app.message_transport','app.message_client_id','app.message_consent_request_id'] LOOP
  BEGIN
   PERFORM set_config(guc_,'',true);
   PERFORM message_assert_device_binding();
   RAISE EXCEPTION 'empty bound identity field admitted: %',guc_;
  EXCEPTION WHEN SQLSTATE 'AKX02' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok matrix_device_assertion_refuses_each_empty_bound_field';
 BEGIN
  PERFORM set_config('app.message_consent_request_id','not-a-uuid',true);
  PERFORM message_assert_device_binding();
  RAISE EXCEPTION 'malformed bound family admitted';
 EXCEPTION WHEN SQLSTATE 'AKX06' THEN RAISE NOTICE 'ok matrix_device_assertion_refuses_malformed_bound_family'; END;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT entity_id,actor_id,attribute_type_id,'uppercase-device',jsonb_set(value,'{consent_request_id}',to_jsonb(upper(family_::text))) FROM entity_actor_attribute WHERE entity_id=a AND attribute_type_id=t AND state_key='verified-device';
 PERFORM set_config('app.message_device','uppercase-device',true),
  set_config('app.message_client_id','verified-client',true),
  set_config('app.message_consent_request_id',family_::text,true);
 PERFORM message_assert_device_binding();
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT entity_id,actor_id,attribute_type_id,'invalid-device',jsonb_set(value,'{consent_request_id}','"invalid"') FROM entity_actor_attribute WHERE entity_id=a AND attribute_type_id=t AND state_key='verified-device';
 BEGIN
  PERFORM set_config('app.message_device','invalid-device',true),
   set_config('app.message_client_id','verified-client',true),
   set_config('app.message_consent_request_id',family_::text,true);
  PERFORM message_assert_device_binding();
  RAISE EXCEPTION 'malformed stored family admitted';
 EXCEPTION WHEN SQLSTATE 'AKX06' THEN NULL; END;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT entity_id,actor_id,attribute_type_id,'claiming-device',value||'{"state":"claiming"}' FROM entity_actor_attribute WHERE entity_id=a AND attribute_type_id=t AND state_key='verified-device';
 BEGIN
  PERFORM set_config('app.message_device','verified-device',true),
   set_config('app.message_client_id','verified-client',true),
   set_config('app.message_consent_request_id',other_::text,true);
  PERFORM message_assert_device_binding();
  RAISE EXCEPTION 'different family admitted';
 EXCEPTION WHEN SQLSTATE 'AKX06' THEN NULL; END;
 BEGIN
  PERFORM set_config('app.message_device','missing-device',true),
   set_config('app.message_client_id','verified-client',true),
   set_config('app.message_consent_request_id',family_::text,true);
  PERFORM message_assert_device_binding();
  RAISE EXCEPTION 'missing binding admitted';
 EXCEPTION WHEN SQLSTATE 'AKX06' THEN NULL; END;
 BEGIN
  PERFORM set_config('app.message_device','verified-device',true),
   set_config('app.message_client_id','other-client',true),
   set_config('app.message_consent_request_id',family_::text,true);
  PERFORM message_assert_device_binding();
  RAISE EXCEPTION 'different client admitted';
 EXCEPTION WHEN SQLSTATE 'AKX06' THEN NULL; END;
 FOREACH state_ IN ARRAY ARRAY['claiming','revoked'] LOOP
  check_device_:=CASE state_ WHEN 'claiming' THEN 'claiming-device' ELSE 'verified-device' END;
  IF state_='revoked' THEN UPDATE entity_actor_attribute SET value=value||'{"state":"revoked"}' WHERE entity_id=a AND attribute_type_id=t AND state_key='verified-device'; END IF;
  BEGIN
   PERFORM set_config('app.message_device',check_device_,true),
    set_config('app.message_client_id','verified-client',true),
    set_config('app.message_consent_request_id',family_::text,true);
   PERFORM message_assert_device_binding();
   RAISE EXCEPTION 'non-live binding admitted for active actor';
  EXCEPTION WHEN SQLSTATE 'AKX06' THEN NULL; END;
 END LOOP;
 IF NOT actor_active(a) THEN RAISE EXCEPTION 'test lost active-actor control'; END IF;
 RAISE NOTICE 'ok matrix_device_fresh_exact_family_liveness';
END $$;
ROLLBACK;
BEGIN;
DO $$
DECLARE a uuid; t uuid; v jsonb; frozen_ jsonb; field_ text; affected_ bigint;
BEGIN
 PERFORM set_write_actor('00000000-0000-0000-0000-00000000000b');
 a:=(create_user_graph(NULL,'device-lifecycle@example.test','Device','Lifecycle','Device lifecycle')->>'user_id')::uuid;
 SELECT id INTO STRICT t FROM attribute_type WHERE namespace='core' AND name='matrix_device';
 v:=jsonb_build_object('requester',a,'provider_subject',uuidv7(),'consent_request_id',uuidv7(),'client_id','lifecycle-client','state','claiming','bound_at',now());
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(a,a,t,'immutable-device',v);
 FOREACH field_ IN ARRAY ARRAY['requester','provider_subject','consent_request_id','client_id','bound_at'] LOOP
  BEGIN
   UPDATE entity_actor_attribute SET value=jsonb_set(value,ARRAY[field_],to_jsonb(uuidv7()))||'{"state":"live"}' WHERE entity_id=a AND attribute_type_id=t;
   RAISE EXCEPTION 'device immutable field changed: %',field_;
  EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 END LOOP;
 UPDATE entity_actor_attribute SET value=value||'{"state":"live"}' WHERE entity_id=a AND attribute_type_id=t;
 BEGIN
  UPDATE entity_actor_attribute SET value=value||'{"state":"claiming"}' WHERE entity_id=a AND attribute_type_id=t;
  RAISE EXCEPTION 'live device regressed to claiming';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 FOREACH field_ IN ARRAY ARRAY['live','revoked'] LOOP
  IF field_='revoked' THEN UPDATE entity_actor_attribute SET value=value||'{"state":"revoked"}' WHERE entity_id=a AND attribute_type_id=t; END IF;
  INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value) VALUES(a,a,t,'immutable-device',v)
   ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET value=entity_actor_attribute.value
   WHERE entity_actor_attribute.value->'requester'=EXCLUDED.value->'requester'
    AND entity_actor_attribute.value->'provider_subject'=EXCLUDED.value->'provider_subject'
    AND entity_actor_attribute.value->'consent_request_id'=EXCLUDED.value->'consent_request_id'
    AND entity_actor_attribute.value->'client_id'=EXCLUDED.value->'client_id'
   RETURNING value INTO frozen_;
  IF frozen_ IS DISTINCT FROM v||jsonb_build_object('state',field_) THEN RAISE EXCEPTION 'same-family replay reset state or bound_at'; END IF;
 END LOOP;
 INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
  VALUES(a,a,t,'immutable-device',v||jsonb_build_object('consent_request_id',uuidv7()))
  ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET value=entity_actor_attribute.value
  WHERE entity_actor_attribute.value->'consent_request_id'=EXCLUDED.value->'consent_request_id';
 GET DIAGNOSTICS affected_=ROW_COUNT;
 IF affected_<>0 THEN RAISE EXCEPTION 'foreign-family claim replayed existing device'; END IF;
 UPDATE entity_actor_attribute SET value=value||'{"state":"revoked"}' WHERE entity_id=a AND attribute_type_id=t;
 BEGIN
  UPDATE entity_actor_attribute SET value=value||'{"state":"live"}' WHERE entity_id=a AND attribute_type_id=t;
  RAISE EXCEPTION 'revoked device revived';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 BEGIN
  DELETE FROM entity_actor_attribute WHERE entity_id=a AND attribute_type_id=t;
  RAISE EXCEPTION 'terminal device family deleted';
 EXCEPTION WHEN SQLSTATE 'AKX07' THEN NULL; END;
 IF (SELECT value FROM entity_actor_attribute WHERE entity_id=a AND attribute_type_id=t) IS DISTINCT FROM v||'{"state":"revoked"}'::jsonb THEN
  RAISE EXCEPTION 'terminal device family changed'; END IF;
 RAISE NOTICE 'ok matrix_device_immutable_family_terminal_and_replay';
END $$;
ROLLBACK;


















BEGIN;
SET CONSTRAINTS ALL IMMEDIATE;
ROLLBACK;











BEGIN;
DO $$
DECLARE reference_ uuid:=public.link_protocol_role('reference');
BEGIN
 IF face_is_fixed(NULL) OR face_is_fixed('{}') OR NOT face_is_fixed('{"face":{}}')
   OR NOT face_is_fixed('{"face":null}') THEN RAISE EXCEPTION 'fixed face declaration predicate drift'; END IF;
 IF link_role_user_visible(public.link_protocol_role('mxc'))
    OR link_role_user_visible(public.link_protocol_role('mxc_avatar'))
    OR link_role_user_visible(uuidv7()) OR link_role_user_visible(NULL)
    OR NOT link_role_user_visible(reference_) THEN RAISE EXCEPTION 'link visibility declaration mismatch'; END IF;
 UPDATE attribute_type SET link_behavior=ROW(true,true,true,false) WHERE id=reference_;
 IF link_role_user_visible(reference_) THEN RAISE EXCEPTION 'hidden declaration allowed links'; END IF;
 BEGIN
  UPDATE attribute_type SET link_behavior=ROW(true,true,true,NULL) WHERE id=reference_;
  RAISE EXCEPTION 'missing visibility declaration was admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok native_link_visibility_is_declared_and_fail_closed';
END $$;
ROLLBACK;

BEGIN;
DO $$
BEGIN
 IF ((SELECT options#>'{activity,subject,entity_types}'='["room"]'::jsonb -- boot_requirement is a plan fact
  FROM attribute_type WHERE namespace='activity' AND name='update.sent.v1')
 AND (SELECT options#>'{activity,subject,entity_types}'='["post"]'::jsonb
      FROM attribute_type WHERE namespace='activity' AND name='discussion.comment.v1')
 AND (SELECT options#>'{activity,subject,entity_types}'='["user","organization","virtual_contributor"]'::jsonb
      FROM attribute_type WHERE namespace='member' AND name='joined.v1')) IS DISTINCT FROM true THEN
  RAISE EXCEPTION 'activity_inventory_preserves_subject_identity'; END IF;
 RAISE NOTICE 'ok activity_inventory_preserves_subject_identity';
END $$;
ROLLBACK;



BEGIN;
DO $$
DECLARE core_ uuid:='00000000-0000-0000-0000-00000000000b'; g jsonb; owner_ uuid; root_ uuid; other_ uuid;
 callout_ uuid; response_ uuid; doc_ uuid; fact_ jsonb; later_ jsonb; row_ record; id_ uuid; count_ bigint;
BEGIN
 PERFORM set_config('app.actor',core_::text,true),set_config('app.requester',core_::text,true);
 g:=create_user_graph('activity-owner','activity-owner@test.invalid','Activity','Owner','Activity owner'); owner_:=(g->>'user_id')::uuid;
 root_:=create_space_graph(platform_id(),'activity-root','Activity root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,owner_); -- switches and parent rights policy are space facts
 other_:=create_space_graph(platform_id(),'activity-other','Activity other','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,owner_); -- switches and parent rights policy are space facts
 callout_:=create_entity_with_profile('post',root_,NULL,'Activity callout',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind,response_kind) VALUES(callout_,'text','text'); -- required creator
 response_:=create_entity_with_profile('post',callout_,NULL,'Activity response',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(response_,'text'); -- required creator
 fact_:=outbox_event_facts('post.response.created.v1',response_,jsonb_build_object('post_id',response_,'parent_id',callout_,
  'root_space_id',other_,'kind','text','notify',false,'occurred_at',transaction_timestamp(),
  'refs',jsonb_build_object('actors',jsonb_build_array(core_),'subjects',jsonb_build_array(response_,callout_,root_)),
  'parent_visibility','forged','authoring',true));
 IF fact_->>'scope_id'<>root_::text OR fact_->>'root_space_id'<>root_::text OR fact_->>'parent_visibility'<>'published'
  OR fact_->'authoring'<>'false'::jsonb OR NOT activity_selected('post.response.created.v1',fact_) THEN
  RAISE EXCEPTION 'stamping accepted caller facts or selection lost published collaboration'; END IF;
 RAISE NOTICE 'ok activity_required_facts_override_caller';
 SELECT * INTO row_ FROM activity_projection('post.response.created.v1',fact_,42); id_:=row_.id;
 IF row_.subject_id<>response_ OR row_.scope_id<>root_ OR row_.root_id<>root_ OR row_.actor_id<>core_
  OR row_.created_at<>transaction_timestamp() OR row_.type<>'post-created' THEN RAISE EXCEPTION 'activity projection mapping'; END IF;
 IF (SELECT subject_id FROM activity_projection('post.response.created.v1',fact_||'{"kind":"task"}',42)) IS DISTINCT FROM response_
  THEN RAISE EXCEPTION 'published task response did not produce post-created activity'; END IF;
 IF (SELECT id FROM activity_projection('post.response.created.v1',fact_,42))<>id_
  OR (SELECT id FROM activity_projection('post.response.created.v1',fact_,43))=id_ THEN RAISE EXCEPTION 'activity original identity drift'; END IF;
 RAISE NOTICE 'ok activity_projection_identity_and_time_frozen';
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::public.authz_scalar WHERE entity_id=callout_ AND fact_id='draft_filter';
 UPDATE entity SET parent_id=other_ WHERE id=callout_;
 later_:=outbox_event_facts('post.response.created.v1',response_,fact_);
 IF activity_selected('post.response.created.v1',later_) OR NOT activity_selected('post.response.created.v1',fact_)
  OR (SELECT scope_id FROM activity_projection('post.response.created.v1',fact_,42))<>root_ THEN
  RAISE EXCEPTION 'consumer selection re-read publication or scope'; END IF;
 RAISE NOTICE 'ok activity_publish_move_after_enqueue_preserves_facts';
 IF activity_selected('post.response.created.v1',fact_||'{"authoring":true}')
  OR activity_selected('post.response.created.v1',fact_||'{"parent_set_kind":"knowledge_base"}')
  OR activity_selected('post.response.created.v1',fact_||'{"kind":"form_response"}') THEN RAISE EXCEPTION 'activity exclusion widened'; END IF;
 RAISE NOTICE 'ok activity_authoring_context_and_private_kind_excluded';
 BEGIN
  PERFORM outbox_event_facts('post.response.created.v1',owner_,fact_);
  RAISE EXCEPTION 'missing required event fact admitted';
 EXCEPTION WHEN SQLSTATE 'AKV04' THEN NULL; END;
 RAISE NOTICE 'ok activity_missing_required_fact_aborts';
 later_:=outbox_event_facts('member.joined.v1',platform_id(),jsonb_build_object('scope_id',root_,'root_space_id',root_));
 IF later_ ? 'scope_id' OR later_ ? 'root_space_id' OR later_->>'resource_type'<>'platform'
  OR activity_selected('member.joined.v1',later_) THEN RAISE EXCEPTION 'non-space member variant fabricated space'; END IF;
 later_:=outbox_event_facts('member.joined.v1',root_,jsonb_build_object('resource_id',root_,'roles',jsonb_build_array('member'),
  'occurred_at',transaction_timestamp(),'attribution',jsonb_build_object('effective',core_,'member',owner_)));
 IF NOT activity_selected('member.joined.v1',later_) OR (SELECT subject_id FROM activity_projection('member.joined.v1',later_,44))<>owner_ THEN
  RAISE EXCEPTION 'member subject is not admitted member'; END IF;
 RAISE NOTICE 'ok activity_membership_domain_and_subject_mapping';
 callout_:=create_entity_with_profile('post',root_,NULL,'Document callout',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind,response_kind,response_policy) VALUES(callout_,'text','document','{"allowed_document_types":["excalidraw","richtext"]}'); -- required creator
 response_:=create_entity_with_profile('post',callout_,NULL,'Board contribution',p_created_by=>'00000000-0000-0000-0000-00000000000b'); INSERT INTO post(id,content_kind) VALUES(response_,'document'); -- required creator
 doc_:=create_entity_with_profile('document',response_,NULL,'Activity board',NULL,NULL,owner_,'excalidraw');
 INSERT INTO document(id,doc_type,role) VALUES(doc_,'excalidraw','content');
 SELECT count(*) INTO count_ FROM activity_producer_routes('createPost',response_);
 IF count_<>1 OR NOT EXISTS(SELECT 1 FROM activity_producer_routes('createPost',response_) WHERE kind='activity.whiteboard.created.v1' AND aggregate_id=doc_) THEN
  RAISE EXCEPTION 'actual contribution document route absent'; END IF;
 IF EXISTS(SELECT 1 FROM activity_producer_routes('initializeDocument',response_)) OR EXISTS(SELECT 1 FROM activity_producer_routes('createPost',callout_)) THEN
  RAISE EXCEPTION 'factory or ordinary post acquired activity route'; END IF;
 RAISE NOTICE 'ok activity_routes_actual_content_only';
 PERFORM outbox_event_facts('post.changed.v1',response_,'{}');
END $$;
SET CONSTRAINTS ALL IMMEDIATE;
ROLLBACK;


BEGIN;
SET CONSTRAINTS ALL IMMEDIATE;
ROLLBACK;

BEGIN;
DO $$
DECLARE g jsonb; owner_ uuid; org_ uuid; core_ uuid; malformed_ jsonb;
BEGIN
 SELECT id INTO STRICT core_ FROM entity WHERE handle='core' AND entity_type='service_actor';
 g:=create_user_graph('roster-capability-owner','roster-capability-owner@test.invalid','Roster','Capability','Roster capability owner');
 owner_:=(g->>'user_id')::uuid;
 IF EXISTS(SELECT FROM credential WHERE actor_id=core_) THEN
  RAISE EXCEPTION 'system attribution actor has credentials'; END IF;
 RAISE NOTICE 'ok native_system_actor_has_no_credentials';

 FOREACH malformed_ IN ARRAY ARRAY['null'::jsonb,'"false"'::jsonb,'{}'::jsonb] LOOP
  BEGIN
   UPDATE credential_allowed_role SET options=jsonb_set(options,'{roster_source}',malformed_)
    WHERE resource_type='platform' AND role::public.authz_relation='audit-reader' AND actor_type=ROW('exact','user')::public.authz_actor_selector;
   RAISE EXCEPTION 'malformed roster classification admitted';
  EXCEPTION WHEN check_violation THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok native_roster_classification_requires_boolean';
 g:=create_organization('roster-capability-agency','Roster capability agency',p_created_by=>owner_,p_creator_roles=>false);
 org_:=(g->>'organization_id')::uuid;
 IF public.actor_acts_for(owner_,org_) THEN
  RAISE EXCEPTION 'fixture actor already represents the organization'; END IF;
 INSERT INTO credential_allowed_role(resource_type,role,actor_type,acts_for,options,holder_floor,invitation_target_binding,direct_grant_new_holder)
  VALUES('organization','audit-reader',ROW('exact','user')::public.authz_actor_selector,true,'{"roster_source":false}','immediate','none','never');
 INSERT INTO credential(actor_id,resource_id,role) VALUES(owner_,org_,'audit-reader');
 IF NOT public.actor_acts_for(owner_,org_) THEN
  RAISE EXCEPTION 'roster classification changed authorization agency'; END IF;
 RAISE NOTICE 'ok native_roster_classification_keeps_authz_agency';
END $$;
SET CONSTRAINTS ALL IMMEDIATE;
ROLLBACK;




BEGIN;
DO $$
-- space_activity_policy.scope (one legal value) is code, not declared
DECLARE options_ jsonb; invalid_ jsonb; valid_ jsonb:='{"window_seconds":604800,"excluded_types":["whiteboard-content-modified"]}'; result_ record;
BEGIN
 SELECT options INTO options_ FROM entity_type_config WHERE entity_type='platform';
 SELECT * INTO STRICT result_ FROM space_activity_policy(options_);
 IF result_."window" IS DISTINCT FROM (options_#>>'{space_activity_policy,window_seconds}')::double precision*interval '1 second'
  OR result_.excluded IS DISTINCT FROM ARRAY(SELECT jsonb_array_elements_text(options_#>'{space_activity_policy,excluded_types}')) THEN
  RAISE EXCEPTION 'validated activity policy differs from the valid seeded policy'; END IF;
 SELECT * INTO STRICT result_ FROM space_activity_policy(jsonb_build_object('space_activity_policy',valid_||'{"window_seconds":0.5,"excluded_types":["a","b","a"]}'));
 IF result_."window"<>interval '0.5 seconds' OR result_.excluded<>ARRAY['a','b','a'] THEN
  RAISE EXCEPTION 'activity policy changed valid interval or exclusion order'; END IF;
 SELECT * INTO STRICT result_ FROM space_activity_policy(jsonb_build_object('space_activity_policy',valid_||'{"excluded_types":[]}'));
 IF result_.excluded IS DISTINCT FROM ARRAY[]::text[] THEN RAISE EXCEPTION 'empty exclusion array changed'; END IF;
 RAISE NOTICE 'ok space_activity_policy_valid_values_equal_existing_projection';
 FOREACH invalid_ IN ARRAY ARRAY[NULL::jsonb,'{}','{"space_activity_policy":null}','{"space_activity_policy":[]}'] LOOP
  BEGIN PERFORM * FROM space_activity_policy(invalid_); RAISE EXCEPTION 'invalid activity scope was accepted';
  EXCEPTION WHEN SQLSTATE 'AKV04' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok space_activity_policy_missing_and_non_own_scope_refused';
 FOREACH invalid_ IN ARRAY ARRAY[valid_-'window_seconds',valid_||'{"window_seconds":null}',
  valid_||'{"window_seconds":0}',valid_||'{"window_seconds":-1}',valid_||'{"window_seconds":"604800"}',
  valid_||'{"window_seconds":"bad"}',valid_||'{"window_seconds":true}',valid_||'{"window_seconds":[]}',
  valid_||'{"window_seconds":{}}',valid_||'{"window_seconds":1e1000}',valid_||'{"window_seconds":1e12}',valid_||'{"window_seconds":0.00000001}'] LOOP
  BEGIN PERFORM * FROM space_activity_policy(jsonb_build_object('space_activity_policy',invalid_));
   RAISE EXCEPTION 'invalid activity window was accepted';
  EXCEPTION WHEN SQLSTATE 'AKV04' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok space_activity_policy_missing_non_numeric_and_non_positive_window_refused';
 FOREACH invalid_ IN ARRAY ARRAY[valid_-'excluded_types',valid_||'{"excluded_types":null}',
  valid_||'{"excluded_types":{}}',valid_||'{"excluded_types":"x"}',valid_||'{"excluded_types":1}',
  valid_||'{"excluded_types":[null]}',valid_||'{"excluded_types":[1]}',valid_||'{"excluded_types":[{}]}'] LOOP
  BEGIN PERFORM * FROM space_activity_policy(jsonb_build_object('space_activity_policy',invalid_));
   RAISE EXCEPTION 'invalid activity exclusions were accepted';
  EXCEPTION WHEN SQLSTATE 'AKV04' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok space_activity_policy_missing_non_array_and_non_string_exclusions_refused';
END $$;
ROLLBACK;

-- Structural factory; full createAgent intent remains planned.
BEGIN;
DO $$
DECLARE owner_ uuid; account_ uuid; source_ uuid; actor_ uuid:=uuidv7(); kb_ uuid:=uuidv7();
 result_ jsonb; expected_ jsonb; mode_ text; selected_ uuid; before_ bigint; probe_ uuid;
BEGIN
 PERFORM set_config('app.actor','',true); PERFORM set_config('app.requester','',true);
 result_:=create_user_graph(NULL,'agent-factory@fixture.invalid','Agent','Owner','Agent owner');
 owner_:=(result_->>'user_id')::uuid; account_:=(result_->>'account_id')::uuid;
 source_:=create_space_graph(platform_id(),NULL,'Agent source','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,owner_); -- switches and parent rights policy are space facts
 result_:=create_agent_graph(account_,NULL,'Factory VC','expert','{"prompts":["Fixture prompt"]}',
   'owned',p_created_by=>owner_,p_id=>actor_,p_knowledge_base_id=>kb_);
 IF result_<>jsonb_build_object('agent_id',actor_,'knowledge_base_id',kb_)
    -- engine and config live on the ai_persona under the ai_server node; discovery_scope and the
    -- who_may_read fact replace search_visibility (db/seed/types/entity_type_config.tsv VC creation_defaults, db/seed/attributes/fact_type.tsv).
    -- the knowledge base is a knowledge_base entity (no space row, no member/lead/admin roles; it owns a bucket).
    OR NOT EXISTS(SELECT 1 FROM entity e JOIN agent a ON a.id=e.id JOIN ai_persona p ON p.id=a.ai_persona_id
      JOIN entity pe ON pe.id=p.id WHERE e.id=actor_
      AND e.parent_id=account_ AND e.created_by=owner_ AND e.entity_type='virtual_contributor'
      AND a.kind::public.authz_entity_kind='vc' AND p.engine='expert' AND p.config='{"prompts":["Fixture prompt"]}'
      AND pe.parent_id='00000000-0000-0000-0000-000000000003'
      AND a.knowledge_kind='space' AND a.knowledge_entity_id=kb_ AND a.listed
      AND a.discovery_scope='own_organization' AND a.status='initializing')
    OR (SELECT (value).string_value FROM entity_fact WHERE entity_id=actor_ AND fact_id='who_may_read') IS DISTINCT FROM 'host_community'
    OR NOT EXISTS(SELECT 1 FROM entity e WHERE e.id=kb_ AND e.parent_id=actor_ AND e.entity_type='knowledge_base')
    OR EXISTS(SELECT 1 FROM space WHERE id=kb_)
    OR (SELECT count(*) FROM profile WHERE entity_id IN (actor_,kb_))<>2
    OR (SELECT count(*) FROM storage_bucket WHERE entity_id IN (actor_,kb_))<>2 THEN
  RAISE EXCEPTION 'agent factory lost explicit identities or canonical graph/defaults'; END IF;
 SELECT options->'creation_defaults' INTO expected_ FROM entity_type_config WHERE entity_type='virtual_contributor';
 -- no privacy key (vc_settings admits none; the visibility is the knowledge_base contents_visible fact;
 -- db/seed/types/entity_type_config.tsv VC creation_defaults)
 IF expected_->'settings' IS DISTINCT FROM '{"data_access_mode":"space_profile_and_contents","interaction_modes":["discussion-tagging"]}'::jsonb
    OR expected_->'platform_settings' IS DISTINCT FROM '{"prompt_graph_editing_enabled":false}'::jsonb THEN
  RAISE EXCEPTION 'agent declared settings defaults differ from legacy creation'; END IF;
 IF NOT EXISTS(SELECT 1 FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
   WHERE a.entity_id=actor_ AND t.namespace='core' AND t.name='vc_settings' AND a.value=expected_->'settings')
   OR NOT EXISTS(SELECT 1 FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
   WHERE a.entity_id=actor_ AND t.namespace='core' AND t.name='vc_platform_settings' AND a.value=expected_->'platform_settings') THEN
  RAISE EXCEPTION 'agent factory mixed or omitted owner/platform settings'; END IF;
 RAISE NOTICE 'ok agent_graph_explicit_ids_defaults_and_owned_knowledge';
 FOREACH mode_ IN ARRAY ARRAY['space','external','none'] LOOP
  selected_:=CASE WHEN mode_='space' THEN source_ END;
  result_:=create_agent_graph(account_,NULL,'Knowledge '||mode_,'expert','{}',mode_,selected_,p_created_by=>owner_);
  IF NOT EXISTS(SELECT 1 FROM agent a WHERE a.id=(result_->>'agent_id')::uuid
      AND a.knowledge_kind=mode_ AND a.knowledge_entity_id IS NOT DISTINCT FROM selected_)
    OR NOT EXISTS(SELECT 1 FROM entity e JOIN profile p ON p.entity_id=e.id -- knowledge_base entity type
      JOIN storage_bucket b ON b.entity_id=e.id WHERE e.id=(result_->>'knowledge_base_id')::uuid
      AND e.parent_id=(result_->>'agent_id')::uuid AND e.entity_type='knowledge_base') THEN
   RAISE EXCEPTION 'selected knowledge replaced owned graph for %',mode_; END IF;
 END LOOP;
 RAISE NOTICE 'ok agent_graph_selected_source_independent_of_owned_knowledge';
 BEGIN
  PERFORM create_agent_graph(account_,NULL,'Retired knowledge kind','expert','{}','documents',source_,p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'retired documents knowledge kind admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 SELECT count(*) INTO before_ FROM entity;
 BEGIN
  PERFORM create_agent_graph(account_,NULL,'Duplicate VC','expert','{}','none',p_id=>actor_,p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'duplicate agent id admitted';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 probe_:=uuidv7();
 BEGIN
  PERFORM create_agent_graph(account_,NULL,'Duplicate KB','expert','{}','none',p_id=>probe_,p_knowledge_base_id=>kb_,p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'duplicate knowledge id admitted';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 IF EXISTS(SELECT 1 FROM entity WHERE id=probe_) OR (SELECT count(*) FROM entity)<>before_ THEN
  RAISE EXCEPTION 'failed agent graph left partial entities'; END IF;
 RAISE NOTICE 'ok agent_graph_duplicate_ids_refuse_atomically';
 BEGIN
  PERFORM create_agent_graph(owner_,NULL,'Wrong account','expert','{}','none',p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'non-account host admitted';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 BEGIN
  PERFORM create_agent_graph(account_,NULL,'Unknown engine','unknown-factory-engine','{}','none',p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'unknown engine admitted';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 BEGIN
  PERFORM create_agent_graph(account_,NULL,'Wrong selection','expert','{}','space',owner_,p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'non-space knowledge admitted';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 BEGIN
  PERFORM create_agent_graph(account_,NULL,'Ambiguous selection','expert','{}','external',source_,p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'unexpected selected id admitted';
 EXCEPTION WHEN invalid_parameter_value THEN NULL; END;
 BEGIN
  PERFORM create_agent_graph(account_,NULL,'Invalid config','expert','[]','none',p_created_by=>owner_); -- required creator
  RAISE EXCEPTION 'non-object config admitted';
 EXCEPTION WHEN invalid_parameter_value THEN NULL; END;
 IF (SELECT count(*) FROM entity)<>before_ THEN RAISE EXCEPTION 'invalid graph left partial entities'; END IF;
 RAISE NOTICE 'ok agent_graph_invalid_inputs_refuse_atomically';
 UPDATE entity_type_config SET options=jsonb_set(options,'{creation_defaults,knowledge_display_name}','"Declared KB"')
  WHERE entity_type='virtual_contributor';
 result_:=create_agent_graph(account_,NULL,'Declared defaults','expert','{}','none',p_created_by=>owner_);
 IF NOT EXISTS(SELECT 1 FROM profile WHERE entity_id=(result_->>'knowledge_base_id')::uuid AND display_name='Declared KB') THEN
  RAISE EXCEPTION 'factory ignored declared default'; END IF;
 RAISE NOTICE 'ok agent_graph_defaults_are_declared';
 SET CONSTRAINTS ALL IMMEDIATE;
END $$;
ROLLBACK;





-- Typed link-role identity, extension and declaration refusals.
BEGIN;
DO $$
DECLARE role_ uuid; link_ uuid; ordinary_ uuid; default_ uuid;
BEGIN
 -- social is one role per network, linkedin, bsky and github
 IF (SELECT count(*) FROM attribute_type WHERE kind='link_role' AND namespace='core.link_role'
     AND name IN ('reference','guidelines','linkedin','bsky','github','cta','website','item')
     AND (link_behavior).authorizes_file AND (link_behavior).portable
     AND (link_behavior).user_writable AND (link_behavior).user_visible)<>8
    OR (SELECT count(*) FROM attribute_type WHERE kind='link_role'
     AND link_role_key IN ('mxc','mxc_avatar') AND NOT (link_behavior).authorizes_file
     AND NOT (link_behavior).portable AND NOT (link_behavior).user_writable
     AND NOT (link_behavior).user_visible)<>2 THEN
  RAISE EXCEPTION 'link-role seed behavior changed';
 END IF;
 INSERT INTO attribute_type(namespace,name,kind,link_behavior)
 VALUES('core.link_role','typed-role-fixture','link_role',ROW(true,true,true,true)) RETURNING id INTO role_;
 INSERT INTO link(owner_entity_id,role,uri) VALUES(platform_id(),role_,'https://example.invalid/link-role')
 RETURNING id INTO link_;
 IF NOT link_role_user_visible(role_) OR NOT role_=ANY(public.blueprint_link_roles()) THEN
  RAISE EXCEPTION 'a declared data role requires code changes'; END IF;
 INSERT INTO link(owner_entity_id,uri) VALUES(platform_id(),'https://example.invalid/default-role')
 RETURNING role INTO default_;
 IF default_ IS DISTINCT FROM public.link_protocol_role('reference') THEN
  RAISE EXCEPTION 'existing reference default changed'; END IF;
 SELECT id INTO STRICT ordinary_ FROM attribute_type WHERE kind<>'link_role' ORDER BY id LIMIT 1;
 BEGIN
  INSERT INTO link(owner_entity_id,role,uri) VALUES(platform_id(),ordinary_,'https://example.invalid/wrong-family');
  RAISE EXCEPTION 'non-link declaration was admitted';
 EXCEPTION WHEN SQLSTATE 'AKF03' THEN NULL; END;
 BEGIN
  UPDATE post_kind SET options=jsonb_set(options,'{content,role}','"absent-role-fixture"') WHERE kind='link';
  RAISE EXCEPTION 'content declaration referenced an absent link role';
 EXCEPTION WHEN SQLSTATE 'AKF03' THEN NULL; END;
 BEGIN
  UPDATE attribute_type SET name='renamed-content-role-fixture'
    WHERE namespace='core.link_role' AND name='item' AND kind='link_role';
  RAISE EXCEPTION 'content declaration lost its link role';
 EXCEPTION WHEN SQLSTATE 'AKF03' THEN NULL; END;
 BEGIN
  UPDATE attribute_type SET kind='setting',link_behavior=NULL WHERE id=role_;
  RAISE EXCEPTION 'referenced role changed family';
 EXCEPTION WHEN SQLSTATE 'AKF03' THEN NULL; END;
 BEGIN
  UPDATE attribute_type SET name='renamed-role-fixture' WHERE id=role_;
  RAISE EXCEPTION 'referenced role was renamed';
 EXCEPTION WHEN SQLSTATE 'AKF03' THEN NULL; END;
 BEGIN
  DELETE FROM attribute_type WHERE id=role_;
  RAISE EXCEPTION 'referenced role was deleted';
 EXCEPTION WHEN SQLSTATE 'AKF03' THEN NULL; END;
 BEGIN
  INSERT INTO attribute_type(namespace,name,kind,link_role_key,link_behavior)
  VALUES('core.link_role','duplicate-protocol-fixture','link_role','mxc',ROW(false,false,false,false));
  RAISE EXCEPTION 'duplicate protocol selector was admitted';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 BEGIN
  INSERT INTO attribute_type(namespace,name,kind,link_behavior)
  VALUES('core.link_role','incomplete-role-fixture','link_role',ROW(true,true,NULL,true));
  RAISE EXCEPTION 'incomplete role behavior was admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 DELETE FROM link WHERE id=link_;
 DELETE FROM attribute_type WHERE id=role_;
 IF EXISTS(SELECT FROM attribute_type WHERE id=role_) THEN
  RAISE EXCEPTION 'unreferenced data role cannot be removed'; END IF;
END $$;
ROLLBACK;

DO $$
BEGIN
 BEGIN
  PERFORM conversation_pair(platform_id(),platform_id());
  RAISE EXCEPTION 'self pair admitted';
 EXCEPTION WHEN SQLSTATE 'AKX02' THEN
  RAISE NOTICE 'ok native_direct_self_pair_rejected';
 END;
END $$;

-- Retained credential inputs, typed structural keys and requirement integrity.
BEGIN;
DO $$
DECLARE first_ bigint; locks_ bigint;
BEGIN
 SELECT COALESCE(max(id),0)+1 INTO first_ FROM public.criterion;
 INSERT INTO public.criterion(id,subject_match,relation,mode,view)
 SELECT first_+i,'held','member','self','direct' FROM generate_series(0,3) i;
 INSERT INTO public.criterion_requirement VALUES(first_,first_+1);
 SET CONSTRAINTS requirement_leaf IMMEDIATE;
 IF NOT EXISTS(SELECT FROM public.criterion_requirement WHERE criterion=first_ AND required=first_+1)
 THEN
  RAISE EXCEPTION 'valid leaf requirement or declaration fence lost'; END IF;
 RAISE NOTICE 'ok a2_requirement_leaf_retains_declared_row';
 SET CONSTRAINTS requirement_leaf DEFERRED;
 BEGIN
  INSERT INTO public.criterion_requirement VALUES(first_+1,first_+2);
  SET CONSTRAINTS requirement_leaf IMMEDIATE;
  RAISE EXCEPTION 'requirement chain admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 SET CONSTRAINTS requirement_leaf DEFERRED;
 BEGIN
  INSERT INTO public.criterion_requirement VALUES(first_+2,first_);
  SET CONSTRAINTS requirement_leaf IMMEDIATE;
  RAISE EXCEPTION 'reverse requirement chain admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 SET CONSTRAINTS requirement_leaf DEFERRED;
 BEGIN
  INSERT INTO public.criterion_requirement VALUES(first_,first_);
  RAISE EXCEPTION 'self requirement admitted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 RAISE NOTICE 'ok a2_requirement_leaf_rejects_both_chain_orders_and_self';
 INSERT INTO public.criterion_requirement VALUES(first_+1,first_+2);
 DELETE FROM public.criterion_requirement WHERE criterion=first_+1;
 UPDATE public.criterion_requirement SET required=first_+3 WHERE criterion=first_;
 SET CONSTRAINTS requirement_leaf IMMEDIATE;
 IF (SELECT array_agg(required) FROM public.criterion_requirement WHERE criterion=first_) IS DISTINCT FROM ARRAY[first_+3] THEN
  RAISE EXCEPTION 'superseded deferred requirement event changed final leaf'; END IF;
 RAISE NOTICE 'ok a2_requirement_leaf_validates_final_rows_after_replacement';
END $$;
ROLLBACK;


BEGIN;
DO $$
DECLARE g jsonb; owner_ uuid; delegate_ uuid; account_ uuid; root_ uuid; child_ uuid;
 source_ uuid; template_ uuid; request_ uuid; absent_ uuid:=uuidv7(); bad_holder_ uuid;
BEGIN
 g:=create_user_graph(NULL,'a2-input-owner@example.test','Input','Owner','Input owner');
 owner_:=(g->>'user_id')::uuid; account_:=(g->>'account_id')::uuid;
 delegate_:=(create_user_graph(NULL,'a2-input-delegate@example.test','Input','Delegate','Input delegate')->>'user_id')::uuid;
 root_:=create_space_graph(platform_id(),NULL,'A2 input root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,platform_id()); -- switches and parent rights policy are space facts
 child_:=create_space_graph(root_,NULL,'A2 input child','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,platform_id()); -- switches and parent rights policy are space facts
 INSERT INTO credential(actor_id,resource_id,role) VALUES(owner_,root_,'member') RETURNING id INTO source_;
 INSERT INTO credential(actor_id,resource_id,role) VALUES(owner_,root_,'lead'),(owner_,child_,'member');
 IF ARRAY(SELECT credential_id FROM public.authz_credential_support_rows() WHERE resource=root_ AND relation='member' ORDER BY credential_id)
    IS DISTINCT FROM ARRAY[source_] THEN
  RAISE EXCEPTION 'indexed credential support mixed resource or role rows'; END IF;
 UPDATE credential SET expires_at=statement_timestamp()-interval '1 second' WHERE id=source_;
 IF EXISTS(SELECT FROM public.authz_credential_support_rows() WHERE resource=root_ AND relation='member')
 OR (SELECT count(*) FROM public.authz_credential_support_rows() WHERE resource=root_ AND relation='lead')<>1
 OR (SELECT count(*) FROM public.authz_credential_support_rows() WHERE resource=child_ AND relation='member')<>1 THEN
  RAISE EXCEPTION 'indexed support lost source expiry or unrelated slice isolation'; END IF;
 RAISE NOTICE 'ok a2_indexed_credential_support_preserves_exact_slice_and_source_expiry';

 template_:=create_entity_with_profile('template',root_,NULL,'A2 scope template',p_created_by=>'00000000-0000-0000-0000-00000000000b'); -- required creator
 INSERT INTO template(id,kind) VALUES(template_,'space');
 IF NOT EXISTS(SELECT FROM public.authz_credential_supports(ARRAY[owner_,delegate_])
     WHERE holder=owner_ AND resource=child_ AND relation='member') THEN
  RAISE EXCEPTION 'checked holder-array support lost a valid assignment'; END IF;
 FOREACH bad_holder_ IN ARRAY ARRAY[absent_,template_] LOOP
  BEGIN
   PERFORM public.authz_credential_supports(ARRAY[owner_,bad_holder_]);
   RAISE EXCEPTION 'checked holder-array support accepted an invalid holder';
  EXCEPTION WHEN invalid_parameter_value THEN
   IF SQLERRM<>'credential input requires declared holders' THEN RAISE; END IF;
  END;
 END LOOP;
 RAISE NOTICE 'ok credential_support_requires_declared_holder_array';
END $$;
ROLLBACK;

-- Identity projection, fact insertion and reconciliation run through the Core writer.
-- Adapter witnesses: TestIdentityCaptureCheckedProjectionAndFactRollback,
-- TestIdentityProjectionSuppressesHistoricalFacts, TestIdentityCaptureCheckedReconcileAuditAndRollback,
-- and TestIdentityCaptureRefusesStaleWritesAndForeignFacts.
BEGIN;
UPDATE entity_type_config SET options=options#-'{audit_categories,identity_reconcile}' WHERE entity_type='platform';
DO $$
BEGIN
 BEGIN
  PERFORM public.authz_identity_audit_policy();
  RAISE EXCEPTION 'missing reconciliation policy was replaced with a default';
 EXCEPTION WHEN SQLSTATE '0A000' THEN NULL; END;
 RAISE NOTICE 'ok actor_identity_audit_policy_missing_declaration_refused';
END $$;
ROLLBACK;

-- SQL coverage: checked identity inventory/bootstrap and structural message locators.
-- Commit the fixture before checking the retained identity inventory.
BEGIN;
CREATE TEMP TABLE m1_identity_fixture(actor_id uuid,external_id uuid,email text);
DO $$
DECLARE external_ uuid:=uuidv7(); email_ text; actor_ uuid;
BEGIN
 email_:=external_::text||'@m1-coverage.example.test';
 actor_:=(create_user_graph(NULL,email_,'M1','Coverage','M1 identity coverage',external_)->>'user_id')::uuid;
 INSERT INTO m1_identity_fixture VALUES(actor_,external_,email_);
END $$;
SET CONSTRAINTS ALL IMMEDIATE;
COMMIT;

BEGIN;
SET LOCAL app.actor='';
SET LOCAL app.requester='';
-- Private identity lookup and inventory require no bound actor.
DO $$
DECLARE fixture_ record; binding_ record;
BEGIN
 SELECT * INTO STRICT fixture_ FROM m1_identity_fixture;
 SELECT * INTO STRICT binding_ FROM authz_identity_find(fixture_.external_id);
 IF binding_.actor_id IS DISTINCT FROM fixture_.actor_id OR binding_.external_id IS DISTINCT FROM fixture_.external_id
  OR binding_.binding_state IS DISTINCT FROM 'bound' OR binding_.entity_type IS DISTINCT FROM 'user'::public.authz_entity_type
  OR binding_.parked_mode IS NOT NULL OR binding_.email IS DISTINCT FROM fixture_.email THEN
  RAISE EXCEPTION 'identity lookup differs from the retained binding'; END IF;
 IF EXISTS(SELECT FROM authz_identity_find(uuidv7())) THEN
  RAISE EXCEPTION 'an unknown external identity resolved a retained actor'; END IF;
 BEGIN
  PERFORM authz_identity_find(NULL);
  RAISE EXCEPTION 'identity lookup accepted a missing external key';
 EXCEPTION WHEN SQLSTATE '22023' THEN NULL; END;
 RAISE NOTICE 'ok m1_identity_find_exact_binding_and_refusals';
END $$;
DO $$
DECLARE fixture_ record;
BEGIN
 SELECT * INTO STRICT fixture_ FROM m1_identity_fixture;
 IF NOT EXISTS(SELECT FROM authz_identity_bindings() b WHERE b.actor_id=fixture_.actor_id AND b.external_id=fixture_.external_id)
  OR EXISTS(SELECT actor_id,external_id FROM authz_identity_bindings()
    EXCEPT SELECT actor_id,external_id::uuid FROM identity_binding WHERE provider='kratos')
  OR EXISTS(SELECT actor_id,external_id::uuid FROM identity_binding WHERE provider='kratos'
    EXCEPT SELECT actor_id,external_id FROM authz_identity_bindings()) THEN
  RAISE EXCEPTION 'bootstrap inventory differs from retained Kratos bindings'; END IF;
 RAISE NOTICE 'ok m1_identity_bindings_unbound_inventory';
END $$;
ROLLBACK;

-- Marker reads are unbound and find only the exact platform setting declaration.
BEGIN;
SELECT set_config('app.actor','',true),set_config('app.requester','',true);
SELECT assert_ok('m1_identity_bootstrap_read_unbound_absent',authz_identity_bootstrap_read() IS NULL);
DO $$
BEGIN
 BEGIN
  UPDATE attribute_type SET allowed_entity_types=ARRAY['user']::public.authz_entity_type[]
  WHERE namespace='identity.capture' AND name='bootstrapped_at';
  PERFORM authz_identity_bootstrap_read();
  RAISE EXCEPTION 'bootstrap marker accepted a non-platform declaration';
 EXCEPTION WHEN no_data_found THEN NULL; END;
 RAISE NOTICE 'ok m1_identity_marker_exact_platform_value_declaration';
END $$;
-- Adapter marker witnesses: TestIdentityCaptureRejectsMalformedOrMissingBootstrapMarker,
-- TestIdentityCaptureNullableBindingsAndBootstrapMarker and TestIdentityCaptureBootstrapThroughCheckedCurrentStore.
ROLLBACK;

DO $$
DECLARE first_ uuid; second_ uuid; pair_ text;
BEGIN
 SELECT actor_id INTO STRICT first_ FROM m1_identity_fixture;
 second_:='00000000-0000-0000-0000-00000000000b';
 pair_:=least(first_,second_)::text||':'||greatest(first_,second_)::text;
 IF conversation_pair(first_,second_) IS DISTINCT FROM pair_ OR conversation_pair(second_,first_) IS DISTINCT FROM pair_ THEN
  RAISE EXCEPTION 'conversation identity depends on participant order'; END IF;
 BEGIN
  PERFORM conversation_pair(first_,first_);
  RAISE EXCEPTION 'a self conversation pair was admitted';
 EXCEPTION WHEN SQLSTATE 'AKX02' THEN NULL; END;
 BEGIN
  PERFORM conversation_pair(NULL,second_);
  RAISE EXCEPTION 'a missing first participant was admitted';
 EXCEPTION WHEN SQLSTATE 'AKX02' THEN NULL; END;
 BEGIN
  PERFORM conversation_pair(first_,NULL);
  RAISE EXCEPTION 'a missing second participant was admitted';
 EXCEPTION WHEN SQLSTATE 'AKX02' THEN NULL; END;
 RAISE NOTICE 'ok m1_conversation_pair_symmetric_distinct_actors';
END $$;

-- SQL controls: read-field enum and anonymous READ annotation.
DO $$
BEGIN
 BEGIN
  PERFORM '{not-a-field}'::public.authz_read_field[];
  RAISE EXCEPTION 'unknown read path field admitted';
 EXCEPTION WHEN SQLSTATE '22P02' THEN NULL; END;
 RAISE NOTICE 'ok read_path_enum_refuses_unknown_fields';
END $$;

BEGIN;
-- Anonymous verdict and invalid-query checks run independently against the same read fixture.
CREATE TEMP TABLE seed_guard_public_read(public_ uuid,private_ uuid) ON COMMIT DROP;
DO $$
DECLARE host_id_ uuid; host_ jsonb; public_ uuid; private_ uuid;
BEGIN
 host_:=create_user_graph(NULL,'c4-read-host@example.test','Read','Host','C4 read host');
 host_id_:=(host_->>'user_id')::uuid;
 PERFORM set_config('app.requester',host_id_::text,true);
 PERFORM set_config('app.actor',host_id_::text,true);
 public_:=create_space_graph(platform_id(),NULL,'C4 public annotation',
   '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"inherit","visibility":"active"}',(host_->>'account_id')::uuid,host_id_); -- switches/privacy are space facts
 private_:=create_space_graph(platform_id(),NULL,'C4 private annotation',
   '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(host_->>'account_id')::uuid,host_id_); -- switches/privacy are space facts
 SET CONSTRAINTS ALL IMMEDIATE;
 SET CONSTRAINTS ALL DEFERRED;

 INSERT INTO seed_guard_public_read VALUES(public_,private_);
END $$;
DO $$
DECLARE public_ uuid; private_ uuid; binding_ public.authz_binding; after_ public.authz_binding;
        visitor_ uuid; privilege_ public.authz_privilege; answers_ jsonb; direct_ jsonb;
BEGIN
 SELECT * INTO STRICT public_,private_ FROM seed_guard_public_read;
 binding_:=public.authz_bound_identity();
 SELECT jsonb_agg(jsonb_build_array(target,allowed) ORDER BY target) INTO answers_
 FROM public.authz_public_read(ARRAY[private_,public_,public_]);
 after_:=public.authz_bound_identity();
 SELECT e.id,c.authz_public_annotation INTO STRICT visitor_,privilege_
 FROM public.entity_type_config c JOIN public.entity e USING(entity_type)
 WHERE c.is_actor AND c.authz_public_annotation IS NOT NULL;
 PERFORM set_config('app.requester',visitor_::text,true);
 PERFORM set_config('app.actor',visitor_::text,true);
 SELECT jsonb_agg(jsonb_build_array(target,allowed) ORDER BY target) INTO direct_
 FROM public.authz_evaluate(ARRAY[ROW(public_,privilege_),ROW(private_,privilege_)]::public.authz_demand[]);
 PERFORM set_config('app.requester',binding_.requester::text,true);
 PERFORM set_config('app.actor',binding_.effective::text,true);
 IF answers_ IS DISTINCT FROM direct_ OR after_ IS DISTINCT FROM binding_
   OR jsonb_array_length(answers_)<>2
   OR NOT EXISTS(SELECT FROM public.authz_public_read(ARRAY[public_]) WHERE target=public_ AND allowed)
   OR NOT EXISTS(SELECT FROM public.authz_public_read(ARRAY[private_]) WHERE target=private_ AND NOT allowed) THEN
  RAISE EXCEPTION 'anonymous READ annotation changed identity, demand set or public/private verdict'; END IF;
 RAISE NOTICE 'ok public_read_uses_anonymous_read_and_preserves_bound_pair';
END $$;

DO $$
DECLARE
 binding_ public.authz_binding:=public.authz_bound_identity();
 visitor_ uuid;
 declaration_ uuid;
 subject_ public.authz_subject;
 question_ public.authz_demand[];
BEGIN
 SELECT ARRAY[ROW(public_,'UPDATE')::public.authz_demand] INTO STRICT question_ FROM seed_guard_public_read;
 IF NOT EXISTS(SELECT FROM public.authz_evaluate(question_) WHERE allowed) THEN
  RAISE EXCEPTION 'the fixture host lacks UPDATE before the delegation mask'; END IF;
 SELECT e.id INTO STRICT visitor_ FROM public.entity e JOIN public.entity_type_config c USING(entity_type)
  WHERE c.authz_public_annotation IS NOT NULL;
 BEGIN
  PERFORM public.authz_subject_of(visitor_,binding_.effective);
  RAISE EXCEPTION 'an absent mask admitted the acting pair';
 EXCEPTION WHEN insufficient_privilege THEN NULL; END;

 SELECT id INTO STRICT declaration_ FROM public.attribute_type WHERE authz_masks_acting;
 INSERT INTO public.entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 VALUES(visitor_,binding_.effective,declaration_,'{}',ROW(false,ARRAY['READ']::public.authz_privilege[],NULL,NULL)
   ::public.authz_delegation_mask);
 subject_:=public.authz_subject_of(visitor_,binding_.effective);
 IF (subject_.mask).privileges IS DISTINCT FROM ARRAY['READ']::public.authz_privilege[] THEN
  RAISE EXCEPTION 'the declared mask did not reach the effective subject';
 END IF;
 PERFORM set_config('app.requester',visitor_::text,true);
 PERFORM set_config('app.actor',binding_.effective::text,true);
 IF NOT EXISTS(SELECT FROM public.authz_evaluate(question_) WHERE NOT allowed) THEN
  RAISE EXCEPTION 'point evaluation ignored the declared mask'; END IF;
 PERFORM set_config('app.requester',binding_.requester::text,true);
 PERFORM set_config('app.actor',binding_.effective::text,true);
 DELETE FROM public.entity_actor_attribute
  WHERE entity_id=visitor_ AND actor_id=binding_.effective AND attribute_type_id=declaration_;
 RAISE NOTICE 'ok keyed_subject_acting_admission_and_mask';
END $$;

SET CONSTRAINTS ALL IMMEDIATE;
SET CONSTRAINTS ALL DEFERRED;
ROLLBACK;

-- Retained copy-plan, permission codec and blueprint portability invariants.
BEGIN;
DO $c2_copy_template$
DECLARE
 g jsonb; actor_ uuid; account_ uuid; source_ uuid; destination_ uuid; draft_ uuid;
 file_a uuid; file_b uuid; hash_ bytea:=sha256('c2-coverage-asset'::bytea); digest_ text;
 settings_ jsonb; exported_ jsonb;
 invalid_ jsonb; key_ text; keys_ jsonb; bound_ jsonb; portable_ jsonb; docs_ jsonb;
 blueprint_ jsonb; bad_ jsonb;
 plan_ public.authz_copy_plan; retained_ public.authz_copy_plan;
 root_ uuid; sub_ uuid; post_ uuid; document_ uuid; choice_set_ uuid; value_ uuid;
BEGIN
 g:=create_user_graph('c2-coverage-owner','c2-coverage-owner@example.invalid','Copy','Owner','Copy owner');
 actor_:=(g->>'user_id')::uuid; account_:=(g->>'account_id')::uuid;
 source_:=create_space_graph(platform_id(),'c2-coverage-source','Copy source',
   '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,actor_); -- switches and parent rights policy are space facts
 destination_:=create_space_graph(platform_id(),'c2-coverage-destination','Copy destination',
   '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',account_,actor_); -- switches and parent rights policy are space facts
 draft_:=create_entity_with_profile('document',source_,NULL,'Adoption source',NULL,NULL,actor_,'richtext');
 INSERT INTO document(id,doc_type,role,draft_expires_at)
 VALUES(draft_,'richtext','standalone',now()+interval '1 day');
 INSERT INTO blob(content_hash,name,size,committed) VALUES(hash_,gen_random_uuid()::text,7,true);
 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(source_,hash_,'image/png',7,'Source asset',actor_,'{"format":"image/png","format_version":1}') RETURNING id INTO file_a;
 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(destination_,hash_,'image/png',7,'Same bytes',actor_,'{"format":"image/png","format_version":1}') RETURNING id INTO file_b;
 PERFORM set_config('app.requester',actor_::text,true);
 PERFORM set_write_actor(actor_);
 digest_:=encode(hash_,'hex');

 -- authz_space_permissions and its decode/join codecs are dropped (the switches are entity_fact rows), so
 -- c2_permission_decode_explicit_false_and_incomplete_refusals and c2_permission_export_roundtrip_unrelated_settings left.

 keys_:=jsonb_build_object(file_a::text,digest_,file_b::text,digest_);
 portable_:=blueprint_rebind(jsonb_build_object('body','/api/files/'||file_a,'uuid',file_a),keys_);
 IF portable_ IS DISTINCT FROM jsonb_build_object('body','blueprint-asset://'||digest_,'uuid',file_a) THEN
  RAISE EXCEPTION 'URI export rewrote unrelated UUID or lost manifest token'; END IF;
 bound_:=jsonb_build_object(destination_::text||':'||digest_,file_b::text);
 IF blueprint_rebind(portable_,bound_,true,destination_) IS DISTINCT FROM
      jsonb_build_object('body','/api/files/'||file_b,'uuid',file_a)
   OR blueprint_rebind(to_jsonb('blueprint-asset://'||repeat('f9',32)),bound_,true,destination_)
      IS DISTINCT FROM to_jsonb('blueprint-asset://'||repeat('f9',32)) THEN
  RAISE EXCEPTION 'URI import lost destination binding or unknown-token prose'; END IF;
 portable_:=blueprint_portable_value(jsonb_build_object('image','/api/files/'||file_a,'title','/api/files/'||file_a),
   '[{"path":"image","kind":"uri"}]',false,keys_);
 IF portable_ IS DISTINCT FROM jsonb_build_object('image','blueprint-asset://'||digest_,'title','/api/files/'||file_a) THEN
  RAISE EXCEPTION 'URI dispatch scanned an undeclared field'; END IF;
 BEGIN
  PERFORM blueprint_rebind(to_jsonb('/api/files/'||file_a),'{}');
  RAISE EXCEPTION 'unmapped export file carrier admitted';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 BEGIN
  PERFORM blueprint_rebind(to_jsonb('/api/files/'||file_a),bound_,true,destination_);
  RAISE EXCEPTION 'raw source file locator admitted on import';
 EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 RAISE NOTICE 'ok c2_uri_rebinding_declared_paths_raw_locator_refusal_and_unknown_prose';

 docs_:=jsonb_build_object('nodes','[{"key":"blank","type":"document","data":{"has_content":false}},{"key":"captured","type":"document","data":{"has_content":true}},{"key":"adopted","type":"document","adopt":"source"}]'::jsonb,
   'artifacts',jsonb_build_object('captured',jsonb_build_object('asset',digest_,'assets','[]'::jsonb)),
   'bindings',jsonb_build_object('documents',jsonb_build_object('captured',jsonb_build_object('source',draft_,'version',1))));
 docs_:=jsonb_set(docs_,'{nodes,2,adopt}',to_jsonb(draft_));
 IF ARRAY(SELECT blueprint_document_keys(docs_)) IS DISTINCT FROM ARRAY['captured']::text[] THEN
  RAISE EXCEPTION 'document capture key enumeration differs'; END IF;
 FOREACH invalid_ IN ARRAY ARRAY[
   docs_- 'artifacts',
   jsonb_set(docs_,'{nodes,0,data}','{}'),
   jsonb_set(docs_,'{artifacts,blank}','{}'),
   jsonb_set(docs_,'{bindings,documents,orphan}','{}'),
   jsonb_set(docs_,'{nodes}','{}')] LOOP
  BEGIN
   PERFORM blueprint_document_keys(invalid_);
   RAISE EXCEPTION 'missing capture or orphan document witness admitted';
  EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok c2_document_capture_keys_blank_adopted_missing_and_orphan_refusals';

 blueprint_:='{"v":1,"root":"root","nodes":[
  {"key":"root","type":"space","profile":{"display_name":"Future space"},"data":{"kind":"space","settings":{"permissions":{"members_create_subspaces":false,"members_create_callouts":false,"inherit_member":false,"allow_subspace_admins_invite_members":false}}},"attributes":[]},
  {"key":"sub","parent":"root","type":"space","profile":{"display_name":"Future child"},"data":{"kind":"space","settings":{"permissions":{"members_create_subspaces":false,"members_create_callouts":false,"inherit_member":false,"allow_subspace_admins_invite_members":false}}},"attributes":[]},
  {"key":"post","parent":"root","type":"post","profile":{"display_name":"Future post"},"data":{"content_kind":"text"},"attributes":[]},
  {"key":"doc","parent":"post","type":"document","profile":{"display_name":"Blank document"},"data":{"doc_type":"richtext","engine":"yjs","has_content":false},"attributes":[]}],
  "choiceSets":[{"key":"stage","owner":"post","type":"core.stage","name":"stages","settings":{},"values":[{"key":"one","value":"One","settings":{},"description":""}]}],
  "labels":[{"owner":"post","value":"one"}],"references":[],"links":[],"defaults":[],"files":[],"assets":{},"artifacts":{},"bindings":{"assets":{},"documents":{}}}';
 blueprint_:=jsonb_set(blueprint_,'{assets}',jsonb_build_object(digest_,jsonb_build_object('digest',digest_,'size',7)));
 blueprint_:=jsonb_set(blueprint_,'{bindings,assets}',jsonb_build_object(digest_,'/api/files/'||file_a));
 blueprint_:=jsonb_set(blueprint_,'{files}',jsonb_build_array(
   jsonb_build_object('owner','root','asset',digest_,'role','attachment'),
   jsonb_build_object('owner','sub','asset',digest_,'role','attachment')));
 blueprint_:=jsonb_set(blueprint_,'{references}',jsonb_build_array(
   jsonb_build_object('owner','root','role','related','target',jsonb_build_object('local','post')),
   jsonb_build_object('owner','post','role','related','target',jsonb_build_object('external',source_))));
 plan_:=public.authz_plan_copy(destination_,NULL,'copy','UPDATE',destination_,blueprint_,NULL);
 retained_:=public.authz_plan_copy(destination_,NULL,'copy','UPDATE',destination_,blueprint_,plan_);
 IF retained_ IS DISTINCT FROM plan_ OR cardinality(plan_.nodes)<>4 OR cardinality(plan_.files)<>2
   OR (plan_.files[1]).bucket=(plan_.files[2]).bucket OR (plan_.files[1]).file_id=(plan_.files[2]).file_id
   OR (plan_.files[1]).source_file IS DISTINCT FROM file_a OR (plan_.files[2]).source_file IS DISTINCT FROM file_a
   OR plan_.blueprint->'references' IS DISTINCT FROM blueprint_->'references' THEN
  RAISE EXCEPTION 'copy expansion lost retained identities, bucket uses or ordinary references'; END IF;
 FOREACH bad_ IN ARRAY ARRAY[
   jsonb_set(blueprint_,'{nodes,2,parent}','"absent"'),
   jsonb_set(blueprint_,'{references,0,role}','"auth_source"'),
   jsonb_set(blueprint_,'{nodes,3,key}','"post"')] LOOP
  BEGIN
   PERFORM public.authz_plan_copy(destination_,NULL,'copy','UPDATE',destination_,bad_,NULL);
   RAISE EXCEPTION 'invalid parent, duplicate key or policy-source reference admitted';
  EXCEPTION WHEN SQLSTATE 'AKB01' THEN NULL; END;
 END LOOP;
 RAISE NOTICE 'ok c2_copy_plan_expansion_retained_ids_bucket_uses_and_graph_reference_refusals';

 root_:=(plan_.nodes[1]).id; sub_:=(plan_.nodes[2]).id;
 post_:=(plan_.nodes[3]).id; document_:=(plan_.nodes[4]).id;
 choice_set_:=(plan_.choice_sets[1]).id; value_:=(plan_.choices[1]).id;
END $c2_copy_template$;
SET CONSTRAINTS ALL IMMEDIATE;
SET CONSTRAINTS ALL DEFERRED;
ROLLBACK;

-- SQL coverage: retained FILE inputs, wrapper refusal, document context and creator identity.
-- Physical rows below have no owner/admission stamp and prove no FILE publication or merge API.
BEGIN;
DO $$
DECLARE rules_ public.authz_creation_rule[];
BEGIN
 IF public.document_creation_privilege('standalone') IS DISTINCT FROM 'CREATE'::public.authz_privilege
    OR public.document_creation_privilege('content') IS DISTINCT FROM 'UPDATE'::public.authz_privilege
    OR public.document_creation_privilege('response_default') IS DISTINCT FROM 'UPDATE'::public.authz_privilege THEN
  RAISE EXCEPTION 'document context lost its declared privilege'; END IF;
 RAISE NOTICE 'ok document_context_exact_privileges';
 SELECT creation_rules INTO STRICT rules_ FROM public.entity_type_config WHERE entity_type='document';
 UPDATE public.entity_type_config SET creation_rules=ARRAY[
  ROW(NULL,NULL,'content','DELETE',NULL)::public.authz_creation_rule] -- the one creation-rule shape
 WHERE entity_type='document';
 IF public.document_creation_privilege('content') IS DISTINCT FROM 'DELETE'::public.authz_privilege THEN
  RAISE EXCEPTION 'document context ignored the current declaration'; END IF;
 BEGIN
  PERFORM public.document_creation_privilege('standalone');
  RAISE EXCEPTION 'missing document context declaration admitted';
 EXCEPTION WHEN SQLSTATE '23514' THEN NULL; END;
 UPDATE public.entity_type_config SET creation_rules=rules_ WHERE entity_type='document';
 RAISE NOTICE 'ok document_context_missing_and_data_change';
END $$;
-- Preserve the physical fixture for independent FILE checks.
CREATE TEMP TABLE seed_guard_dev3(actor_ uuid,other_ uuid,guest_ uuid,source_ uuid,guest_file_ uuid) ON COMMIT DROP;
DO $$
DECLARE graph_ jsonb; actor_ uuid; other_ uuid; guest_ uuid; bucket_ uuid; other_bucket_ uuid;
 source_ uuid; guest_file_ uuid; hash_ bytea:=sha256('dev3-coverage-collision'::bytea);
 guest_hash_ bytea:=sha256('dev3-coverage-guest'::bytea);
BEGIN
 graph_:=public.create_user_graph('dev3-cover-owner','dev3-cover-owner@example.invalid','Coverage','Owner','Coverage Owner');
 actor_:=(graph_->>'user_id')::uuid;
 bucket_:=public.create_space_graph(public.platform_id(),'dev3-cover-root','Coverage root',
  '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(graph_->>'account_id')::uuid,actor_); -- switches and parent rights policy are space facts
 graph_:=public.create_user_graph('dev3-cover-other','dev3-cover-other@example.invalid','Coverage','Other','Coverage Other');
 other_:=(graph_->>'user_id')::uuid;
 other_bucket_:=public.create_space_graph(public.platform_id(),'dev3-cover-other-root','Coverage other root',
  '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(graph_->>'account_id')::uuid,other_); -- switches and parent rights policy are space facts
 guest_:=public.create_guest_graph('Coverage guest','dev3-coverage-guest-session',now()+interval '1 day');
 INSERT INTO public.blob(content_hash,name,size,committed) VALUES(hash_,gen_random_uuid()::text,1,false),(guest_hash_,gen_random_uuid()::text,1,true);
 INSERT INTO public.file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(bucket_,hash_,'image/png',1,'Coverage source',actor_,'{"format":"image/png","format_version":1}') RETURNING id INTO source_;
 INSERT INTO public.file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(bucket_,guest_hash_,'image/png',1,'Coverage guest file',guest_,'{"format":"image/png","format_version":1}') RETURNING id INTO guest_file_;

 INSERT INTO seed_guard_dev3 VALUES(actor_,other_,guest_,source_,guest_file_);
END $$;
DO $$
DECLARE actor_ uuid; other_ uuid; guest_ uuid; source_ uuid; guest_file_ uuid;
BEGIN
 SELECT * INTO STRICT actor_,other_,guest_,source_,guest_file_ FROM seed_guard_dev3;
 PERFORM set_config('app.actor',actor_::text,true),set_config('app.requester',actor_::text,true);
 PERFORM set_config('app.requester',actor_::text,true);
 IF EXISTS(SELECT FROM public.file_access_set(actor_,'{}'::uuid[]))
    OR EXISTS(SELECT FROM public.file_access_set(actor_,ARRAY[uuidv7()])) THEN
  RAISE EXCEPTION 'empty or absent FILE request produced an access row'; END IF;
 RAISE NOTICE 'ok file_access_empty_and_absent_are_no_answers';
END $$;
DO $$
DECLARE actor_ uuid; other_ uuid; guest_ uuid; source_ uuid; guest_file_ uuid;
BEGIN
 SELECT * INTO STRICT actor_,other_,guest_,source_,guest_file_ FROM seed_guard_dev3;
 PERFORM set_config('app.actor',actor_::text,true),set_config('app.requester',actor_::text,true);
 IF NOT EXISTS(SELECT FROM public.file WHERE id=source_) THEN RAISE EXCEPTION 'FILE unsupported witness lacks real row'; END IF;
 BEGIN
  INSERT INTO public.inheritance(id,target_id,edge,excluded)
    SELECT i,f.bucket_id,'auth_source','{}' FROM public.file f CROSS JOIN (VALUES(-91001),(-91002)) ids(i)
    WHERE f.id=source_;
  PERFORM public.file_access_set(actor_,ARRAY[source_]);
  RAISE EXCEPTION 'unsupported FILE demand became an access answer';
 EXCEPTION WHEN SQLSTATE '0A000' THEN
  IF SQLERRM<>'unsupported authorization input: incomplete model' THEN RAISE; END IF;
 END;
 RAISE NOTICE 'ok file_access_propagates_unsupported_admin_demand';
END $$;
SET CONSTRAINTS ALL IMMEDIATE;
SET CONSTRAINTS ALL DEFERRED;
ROLLBACK;

BEGIN;
-- Typed declarations remain separate from frozen authority and inactive readers.
SELECT assert_ok('t11_import_seeds_do_not_materialize_identities', NOT EXISTS (
 SELECT FROM platform_actor_seed s JOIN entity e ON e.handle=s.handle));
-- platform_actor_seed holds the seven unrecorded rows only; legacy-unclaimed-owner leaves (db/seed/platform/platform_actor_seed.tsv)
SELECT assert_ok('t11_secret_input_and_stored_reference_are_distinct', EXISTS (
 SELECT FROM agent_config_secret_path WHERE kind::text='vc' AND input_path='/external/api_key'
 AND reference_path='/external/secret_id' AND input_path<>reference_path));
SELECT assert_ok('t11_retention_does_not_duplicate_live_or_unbound_policies', NOT EXISTS (
 SELECT FROM retention_policy WHERE relation IN ('document'::regclass,'notification'::regclass,'guest'::regclass)));
SELECT assert_ok('t11_pack_order_is_created_desc', EXISTS ( -- keyed by entity type
 SELECT FROM entity_list_order WHERE kind='innovation_pack' AND column_name='created_at' AND descending));
DO $$ BEGIN
 BEGIN
  INSERT INTO entity_marker(name,entity_id) VALUES ('invalid-target','ffffffff-ffff-ffff-ffff-ffffffffffff');
  RAISE EXCEPTION 'marker admitted a missing entity';
 EXCEPTION WHEN foreign_key_violation THEN RAISE NOTICE 'ok t11_marker_requires_existing_identity'; END;
END $$;

ROLLBACK;

-- Typed choice selections replace the JSON mask.
BEGIN;
-- The catalogue holds the 11 legacy MCP tools (db/seed/attributes/choice.tsv:41-51);
-- no agent selects one in the seed (selection stays a typed label subset).
DO $$ DECLARE set_ uuid; first_ uuid; second_ uuid;
 core_ uuid:='00000000-0000-0000-0000-00000000000b'; other_ uuid;
BEGIN
 other_:=create_entity_with_profile('service_actor',platform_id(),NULL,'Other agent',p_created_by=>core_); INSERT INTO agent(id,entity_type,kind,status) VALUES(other_,'service_actor','service','ready');
 SELECT s.id INTO STRICT set_ FROM choice_set s JOIN attribute_type a ON a.id=s.attribute_type_id
  WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default';
 INSERT INTO choice(choice_set_id,value) VALUES(set_,'guard-assistant-first') RETURNING id INTO first_;
 INSERT INTO choice(choice_set_id,value) VALUES(set_,'guard-assistant-second') RETURNING id INTO second_;
 INSERT INTO label(entity_id,value_id) VALUES(core_,first_),(core_,second_),(other_,first_);
 IF (SELECT count(*)=2 FROM agent g JOIN label l ON l.entity_id=g.id JOIN choice c ON c.id=l.value_id
   WHERE g.id=core_ AND c.choice_set_id=set_ AND l.actor_id IS NULL) IS NOT TRUE THEN
  RAISE EXCEPTION 'agent selection is not its own distinct subset'; END IF;
 BEGIN INSERT INTO label(entity_id,value_id) VALUES(core_,first_);
  RAISE EXCEPTION 'duplicate capability selection accepted';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 BEGIN INSERT INTO label(entity_id,value_id) VALUES(core_,gen_random_uuid());
  RAISE EXCEPTION 'undeclared capability selection accepted';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 BEGIN INSERT INTO label(entity_id,value_id,actor_id) VALUES(core_,first_,other_);
  RAISE EXCEPTION 'per-actor slot accepted on agent selection';
 EXCEPTION WHEN SQLSTATE 'AKC02' THEN NULL; END;
 BEGIN INSERT INTO label(entity_id,value_id) VALUES(core_,NULL);
  RAISE EXCEPTION 'NULL selected capability accepted';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 DELETE FROM label WHERE entity_id=core_ AND value_id=second_;
 IF EXISTS(SELECT FROM label WHERE entity_id=core_ AND value_id=second_)
  OR NOT EXISTS(SELECT FROM label WHERE entity_id=other_ AND value_id=first_) THEN
  RAISE EXCEPTION 'disabled selection or independent agent subset failed'; END IF;
 RAISE NOTICE 'ok assistant_grant_typed_subset';
END $$;
ROLLBACK;

-- Rigid invocation references.
BEGIN;
DO $$
DECLARE graph_ jsonb; agent_graph_ jsonb; actor_ uuid; account_ uuid;
 key_ uuid:=uuidv7(); invocation_ uuid:=uuidv7();
BEGIN
 graph_:=create_user_graph(NULL,'t12-keys@example.test','Key','Owner','Key owner');
 actor_:=(graph_->>'user_id')::uuid;
 account_:=(graph_->>'account_id')::uuid;
 agent_graph_:=create_agent_graph(account_,NULL,'Invocation agent','expert','{}','owned',p_created_by=>actor_);
 INSERT INTO api_key(id,actor_id,name,key_hash,scopes)
 VALUES(key_,actor_,'Read key',decode(repeat('ab',32),'hex'),ARRAY['read']);
 BEGIN
  UPDATE api_key SET key_hash='\x00'::bytea WHERE id=key_;
  RAISE EXCEPTION 'non-SHA256 API-key hash accepted';
 EXCEPTION WHEN check_violation THEN NULL; END;
 UPDATE api_key SET scopes=ARRAY['read','tools'] WHERE id=key_;
 -- api_key_revocation is dropped; revocation is api_key.revoked_at with the FK api_key.revoked_by
 UPDATE api_key SET revoked_at=now(),revoked_by=actor_ WHERE id=key_;
 BEGIN
  UPDATE api_key SET revoked_by=uuidv7() WHERE id=key_;
  RAISE EXCEPTION 'revocation with a dangling actor accepted';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id)
 VALUES(invocation_,(agent_graph_->>'agent_id')::uuid,actor_,'ingest',
   (agent_graph_->>'knowledge_base_id')::uuid,account_);
 BEGIN
  UPDATE ai_invocation SET agent_id=NULL WHERE id=invocation_;
  RAISE EXCEPTION 'invocation without its agent accepted';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 BEGIN
  UPDATE ai_invocation SET on_behalf_of=NULL WHERE id=invocation_;
  RAISE EXCEPTION 'invocation without its acting actor accepted';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 BEGIN
  UPDATE ai_invocation SET target_id=NULL WHERE id=invocation_;
  RAISE EXCEPTION 'invocation without its target accepted';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 BEGIN
  UPDATE ai_invocation SET account_id=NULL WHERE id=invocation_;
  RAISE EXCEPTION 'invocation without its billing identity accepted';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 RAISE NOTICE 'ok t12_key_scopes_revocation_and_invocation_references';
END $$;
ROLLBACK;

-- Several reply chains, each with one binding and a root in that room.
BEGIN;
DO $$
DECLARE graph_ jsonb; agent_ jsonb; other_ jsonb; actor_ uuid; account_ uuid;
 room_ uuid; foreign_room_ uuid; conversation_ uuid; root_ uuid; second_ uuid; foreign_root_ uuid;
BEGIN
 graph_:=create_user_graph(NULL,'t12-bindings@example.test','Binding','Owner','Binding owner');
 actor_:=(graph_->>'user_id')::uuid; account_:=(graph_->>'account_id')::uuid;
 agent_:=create_agent_graph(account_,NULL,'First bound agent','expert','{}','owned',p_created_by=>actor_);
 other_:=create_agent_graph(account_,NULL,'Second bound agent','expert','{}','owned',p_created_by=>actor_);
 -- a knowledge base parents posts and documents, not rooms; content rooms hang under its post, and a group
 -- room under messaging (db/seed/types/entity_type_allowed_hierarchy.tsv)
 root_:=create_entity_with_profile('post',(agent_->>'knowledge_base_id')::uuid,NULL,'Knowledge post',p_created_by=>actor_);
 INSERT INTO post(id,content_kind) VALUES(root_,'text');
 room_:=create_entity_with_profile('room',root_,NULL,'Content room',p_created_by=>actor_);
 foreign_room_:=create_entity_with_profile('room',root_,NULL,'Other content room',p_created_by=>actor_);
 conversation_:=create_entity_with_profile('room','00000000-0000-0000-0000-000000000002',NULL,'Agent conversation',p_created_by=>actor_);
 INSERT INTO room(id,kind) VALUES(room_,'comments'),(foreign_room_,'comments'),(conversation_,'group');
 PERFORM set_config('app.requester',actor_::text,true);
 PERFORM set_write_actor(actor_);
 PERFORM set_config('app.message_transport','server',true);
 INSERT INTO message(scope_id,kind_id,sender_id,payload,dedupe_key,request_hash,origin_server_ts)
 SELECT room_,id,actor_,'{"body":"First root","refs":{"actors":[],"subjects":[]}}',sha256('t12-root-one'::bytea),sha256('t12-root-one'::bytea),1
 FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id INTO root_;
 INSERT INTO message(scope_id,kind_id,sender_id,payload,dedupe_key,request_hash,origin_server_ts)
 SELECT room_,id,actor_,'{"body":"Second root","refs":{"actors":[],"subjects":[]}}',sha256('t12-root-two'::bytea),sha256('t12-root-two'::bytea),2
 FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id INTO second_;
 INSERT INTO message(scope_id,kind_id,sender_id,payload,dedupe_key,request_hash,origin_server_ts)
 SELECT foreign_room_,id,actor_,'{"body":"Other room root","refs":{"actors":[],"subjects":[]}}',sha256('t12-root-foreign'::bytea),sha256('t12-root-foreign'::bytea),1
 FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id INTO foreign_root_;
 INSERT INTO room_agent(room_id,agent_id) VALUES(conversation_,(agent_->>'agent_id')::uuid);
 INSERT INTO room_agent_reply(room_id,reply_root_id,agent_id)
 VALUES(room_,root_,(agent_->>'agent_id')::uuid),(room_,second_,(other_->>'agent_id')::uuid);
 BEGIN
  INSERT INTO room_agent(room_id,agent_id) VALUES(conversation_,(other_->>'agent_id')::uuid);
  RAISE EXCEPTION 'a conversation acquired two bindings';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 BEGIN
  INSERT INTO room_agent_reply(room_id,reply_root_id,agent_id) VALUES(room_,root_,(other_->>'agent_id')::uuid);
  RAISE EXCEPTION 'a reply root acquired two bindings';
 EXCEPTION WHEN unique_violation THEN NULL; END;
 BEGIN
  INSERT INTO room_agent_reply(room_id,reply_root_id,agent_id) VALUES(room_,foreign_root_,(agent_->>'agent_id')::uuid);
  RAISE EXCEPTION 'a binding selected another room root';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 BEGIN
  UPDATE room_agent_reply SET reply_root_id=foreign_root_ WHERE room_id=room_ AND reply_root_id=second_;
  RAISE EXCEPTION 'a binding was moved to another room root';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 BEGIN
  UPDATE room_agent_reply SET reply_root_id=NULL WHERE room_id=room_ AND reply_root_id=root_;
  RAISE EXCEPTION 'a reply binding lost its required root';
 EXCEPTION WHEN not_null_violation THEN NULL; END;
 BEGIN
  UPDATE room_agent_reply SET agent_id=uuidv7() WHERE room_id=room_ AND reply_root_id=root_;
  RAISE EXCEPTION 'a binding selected an absent agent';
 EXCEPTION WHEN foreign_key_violation THEN NULL; END;
 IF (SELECT count(DISTINCT agent_id) FROM room_agent_reply WHERE room_id=room_)<>2 THEN
  RAISE EXCEPTION 'independent reply chains did not retain their own agents'; END IF;
 RAISE NOTICE 'ok t12_room_agent_typed_scopes_and_root_membership';
END $$;
ROLLBACK;

BEGIN;
DO $$ DECLARE g jsonb; s uuid; constraint_ text;
BEGIN
 g:=create_user_graph(NULL,'t14-origin@example.test','Space','Origin','Space origin');
 s:=create_space_graph(platform_id(),NULL,'fixture origin', -- switches and parent rights policy are space facts
  '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',(g->>'account_id')::uuid,platform_id()); -- switches and parent rights policy are space facts
 UPDATE space SET origin_template_id=platform_id() WHERE id=s;
 IF (SELECT origin_template_id FROM space WHERE id=s) IS DISTINCT FROM platform_id() THEN
  RAISE EXCEPTION 'existing permanent origin entity rejected'; END IF;
 BEGIN
  UPDATE space SET origin_template_id=uuidv7() WHERE id=s;
  RAISE EXCEPTION 'missing origin entity admitted';
 EXCEPTION WHEN foreign_key_violation THEN
  GET STACKED DIAGNOSTICS constraint_=CONSTRAINT_NAME;
  IF constraint_<>'space_origin_template_id_fkey' THEN RAISE; END IF;
 END;
 UPDATE space SET origin_template_id=NULL WHERE id=s;
 IF (SELECT origin_template_id FROM space WHERE id=s) IS NOT NULL THEN
  RAISE EXCEPTION 'absent source origin did not remain NULL'; END IF;
 RAISE NOTICE 'ok t14_space_origin_fk_and_absence';
END $$;
ROLLBACK;

-- The factory and importer share the declared lifecycle.
BEGIN;
DO $$
DECLARE req uuid:=uuidv7();
BEGIN
 IF (SELECT count(*) FROM lifecycle_transition WHERE kind='membership_request:platform_invitation')<>2
  OR NOT EXISTS(SELECT FROM lifecycle_transition WHERE kind='membership_request:platform_invitation' AND
      (from_state,event,to_state,control,privilege)=('invited','CANCEL','cancelled','privilege','DELETE'))
  OR NOT EXISTS(SELECT FROM lifecycle_transition WHERE kind='membership_request:platform_invitation' AND
      (from_state,event,to_state,control)=('invited','CLAIM','archived','system') AND privilege IS NULL) THEN
  RAISE EXCEPTION 'platform invitation has an undeclared lifecycle edge'; END IF;
 PERFORM create_membership_request(req,platform_id(),'platform_invitation',NULL,'platform-invitation@example.test',
  '{}',NULL,NULL,NULL,'00000000-0000-0000-0000-00000000000b',now(),NULL,false);
 IF NOT EXISTS(SELECT FROM membership_request r JOIN entity_fact f ON f.entity_id=r.id
   WHERE r.id=req AND r.state='invited' AND r.profile_created=false AND r.actor_id IS NULL
    AND r.machine='membership_request:platform_invitation' AND f.fact_id='lifecycle_state'
    AND f.machine=r.machine AND f.state=r.state) THEN
  RAISE EXCEPTION 'platform invitation factory did not initialize the declared state and progress'; END IF;
 RAISE NOTICE 'ok platform_invitation_factory_invited_and_edges_declared';
END $$;
ROLLBACK;

-- Only the space and organisation entry roles differ.
DO $$
BEGIN
 IF (SELECT count(*) FROM credential_allowed_role WHERE grant_privilege<>revoke_privilege)<>12
  OR (SELECT count(*) FROM credential_allowed_role WHERE resource_type='space' AND role::text='member'
      AND grant_privilege<>revoke_privilege)<>10
  OR (SELECT count(*) FROM credential_allowed_role WHERE resource_type='organization' AND role::text='associate'
      AND grant_privilege<>revoke_privilege)<>2
  OR EXISTS(SELECT FROM credential_allowed_role WHERE revoke_privilege IS DISTINCT FROM
      CASE WHEN resource_type='platform' THEN grant_privilege
           WHEN resource_type='document' AND actor_type=ROW('exact','guest')::authz_actor_selector
            AND role::text IN ('guest-contributor','guest-viewer') AND 'invite'=ANY(entry_modes)
           THEN 'PUBLIC_SHARE'::authz_privilege
           WHEN resource_type='organization'
            AND actor_type IN (ROW('exact','user')::authz_actor_selector,ROW('any',NULL)::authz_actor_selector)
            AND role::text IN ('admin','associate','owner')
           THEN 'PLATFORM_SUPPORT_ORG_MEMBERSHIP'::authz_privilege
           ELSE 'GRANT'::authz_privilege END)
  OR (SELECT count(*) FROM credential_allowed_role WHERE resource_type='organization'
      AND actor_type IN (ROW('exact','user')::authz_actor_selector,ROW('any',NULL)::authz_actor_selector)
      AND role::text IN ('admin','associate','owner')
      AND ((actor_type).mode='exact' OR max_holders=0)
      AND grant_privilege=CASE WHEN role::text='associate' THEN 'ASSIGN'::authz_privilege
                              ELSE 'PLATFORM_SUPPORT_ORG_MEMBERSHIP'::authz_privilege END)<>6
  OR (SELECT count(*) FROM credential_allowed_role WHERE resource_type='platform' AND revoke_privilege='PLATFORM_ROLES_ASSIGN')<>30
  OR (SELECT count(*) FROM credential_allowed_role WHERE resource_type='platform' AND revoke_privilege='FEATURE_ROLE_ASSIGN')<>12
 THEN RAISE EXCEPTION 'revoke privilege declarations diverged from their role contract'; END IF;
 RAISE NOTICE 'ok role_revoke_privilege_declared_per_row';
END $$;

-- Every kind a parking proof pair names admits that pair's transition mode.
SELECT assert_ok('parking_proof_pairs_name_admitted_modes', NOT EXISTS (
  SELECT FROM entity_type_config c
  CROSS JOIN LATERAL jsonb_array_elements(c.options->'proof_pairs') p
  CROSS JOIN LATERAL jsonb_array_elements_text(p->'parked_from') k
  WHERE c.entity_type='parked_actor' AND p->>'transition' IN ('kept','scrub')
    AND ((c.options->'modes'->k) ? (p->>'transition')) IS NOT TRUE));
