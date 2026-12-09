-- Only etl/legacy are harness bookkeeping. Public is the unchanged target DDL;
-- all target constraints and triggers remain enabled throughout the load.
CREATE TABLE etl.failures(stage text, sqlstate text);
CREATE TABLE etl.outcomes(source_table text PRIMARY KEY, mapped bigint DEFAULT 0,
  partial bigint DEFAULT 0, dropped bigint DEFAULT 0);
CREATE TABLE etl.residual(source_table text,source_id uuid,reason text,PRIMARY KEY(source_table,source_id));
CREATE FUNCTION etl.attempt(stage text, statement text) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  EXECUTE statement;
  SET CONSTRAINTS ALL IMMEDIATE;
  SET CONSTRAINTS ALL DEFERRED;
EXCEPTION WHEN OTHERS THEN
  INSERT INTO etl.failures VALUES(stage, SQLSTATE);
END $$;
CREATE TABLE etl.profile_owner(source_id uuid, owner_id uuid PRIMARY KEY);
CREATE TABLE etl.identities(user_id uuid PRIMARY KEY,kratos_identity_id uuid UNIQUE NOT NULL);
INSERT INTO etl.identities SELECT * FROM jsonb_to_recordset(
  coalesce(current_setting('etl.identities',true),'[]')::jsonb) AS i(user_id uuid,kratos_identity_id uuid);
CREATE FUNCTION etl.response_kind(settings jsonb) RETURNS text LANGUAGE plpgsql AS $$
DECLARE kinds text[]; BEGIN
  SELECT array_agg(DISTINCT CASE v WHEN 'post' THEN 'text' WHEN 'link' THEN 'link'
    ELSE 'UNSUPPORTED' END) INTO kinds
  FROM jsonb_array_elements_text(settings#>'{contribution,allowedTypes}') t(v);
  IF cardinality(kinds)>1 OR 'UNSUPPORTED'=ANY(kinds) THEN
    RAISE EXCEPTION 'ambiguous or unsupported response policy' USING ERRCODE='22023';
  END IF;
  RETURN kinds[1];
END $$;

CREATE TABLE etl.setting_rule(source_path text[] PRIMARY KEY,target_path text[],translation jsonb,disposition text);
INSERT INTO etl.setting_rule VALUES
 ('{membership,policy}','{join_policy}','{"open":"open","applications":"apply","invitations":"invite"}',NULL),
 ('{membership,trustedOrganizations}',NULL,NULL,'unresolved'),
 ('{membership,allowSubspaceAdminsToInviteMembers}',NULL,NULL,'unresolved'),
 ('{collaboration,allowMembersToCreateSubspaces}','{permissions,members_create_subspaces}',NULL,NULL),
 ('{collaboration,allowMembersToCreateCallouts}','{permissions,members_create_callouts}',NULL,NULL),
 ('{collaboration,inheritMembershipRights}','{permissions,inherit_member}',NULL,NULL),
 ('{collaboration,allowEventsFromSubspaces}','{events_from_subspaces}',NULL,NULL),
 ('{collaboration,allowMembersToVideoCall}','{permissions,members_video_call}',NULL,NULL),
 ('{collaboration,allowGuestContributions}','{permissions,guest_contributions}',NULL,NULL),
 ('{privacy,mode}','{permissions,inherit_audience}','{"public":true,"private":false}',NULL),
 ('{privacy,allowPlatformSupportAsAdmin}','{permissions,support_as_admin}',NULL,NULL),
 ('{privacy,userInformationVisibility}','{user_information_visibility}',NULL,NULL),
 ('{sortMode}','{sort_mode}',NULL,NULL),
 ('{layout,calloutDescriptionDisplayMode}',NULL,NULL,'dropped');
CREATE FUNCTION etl.space_settings(owner_id uuid,settings jsonb) RETURNS jsonb LANGUAGE plpgsql AS $$
DECLARE leaf record; rule_ etl.setting_rule; value_ jsonb; result jsonb:='{"permissions":{}}';
BEGIN
  IF jsonb_typeof(settings) IS DISTINCT FROM 'object' THEN
    RAISE EXCEPTION 'legacy space settings must be an object' USING ERRCODE='22023';
  END IF;
  FOR leaf IN WITH RECURSIVE leaves(path,value) AS (
    SELECT '{}'::text[],settings
    UNION ALL SELECT p.path||child.key,child.value FROM leaves p
      CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(p.value)='object' THEN p.value ELSE '{}' END) child
  ) SELECT * FROM leaves WHERE cardinality(path)>0 AND (jsonb_typeof(value)<>'object' OR value='{}') LOOP
    SELECT * INTO rule_ FROM etl.setting_rule WHERE source_path=leaf.path;
    IF NOT FOUND THEN
      IF leaf.value='{}' AND EXISTS(SELECT 1 FROM etl.setting_rule WHERE source_path[1:cardinality(leaf.path)]=leaf.path) THEN
        CONTINUE;
      END IF;
      RAISE EXCEPTION 'undeclared legacy settings path' USING ERRCODE='22023';
    END IF;
    IF rule_.target_path IS NULL THEN
      IF rule_.disposition='unresolved' AND leaf.value NOT IN ('[]'::jsonb,'false'::jsonb,'null'::jsonb) THEN
        INSERT INTO etl.residual VALUES('space.settings.'||array_to_string(leaf.path,'.'),owner_id,
          'legacy setting has no landed materializer; source retained, no replacement key');
      END IF;
      CONTINUE;
    END IF;
    value_:=CASE WHEN rule_.translation IS NULL THEN leaf.value ELSE rule_.translation->(leaf.value#>>'{}') END;
    IF value_ IS NULL THEN RAISE EXCEPTION 'unknown legacy settings value' USING ERRCODE='22023'; END IF;
    result:=jsonb_set(result,rule_.target_path,value_);
  END LOOP;
  RETURN result;
END $$;

INSERT INTO entity(id,entity_type,parent_id,handle,created_at,updated_at)
SELECT a.id,a.type,platform_id(),a."nameID",a."createdDate",a."updatedDate"
FROM legacy.actor a WHERE a.type IN ('user','organization');
INSERT INTO "user"(id,email,first_name,last_name,phone)
SELECT u.id,u.email,u."firstName",u."lastName",u.phone FROM legacy."user" u;
INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
SELECT u.id,'kratos',coalesce(i.kratos_identity_id,u."authenticationID")::text,'bound',transaction_timestamp()
FROM legacy."user" u LEFT JOIN etl.identities i ON i.user_id=u.id
WHERE coalesce(i.kratos_identity_id,u."authenticationID") IS NOT NULL;
INSERT INTO organization(id,legal_name,domain,website,contact_email)
SELECT id,"legalEntityName",domain,website,"contactEmail" FROM legacy.organization;
INSERT INTO etl.profile_owner SELECT "profileId",id FROM legacy.actor WHERE type IN ('user','organization');
INSERT INTO profile(entity_id,display_name,tagline,description,updated_at)
SELECT o.owner_id,p."displayName",p.tagline,p.description,p."updatedDate"
FROM etl.profile_owner o JOIN legacy.profile p ON p.id=o.source_id;

INSERT INTO entity(id,entity_type,parent_id,created_at,updated_at)
SELECT a.id,'account',coalesce(u.id,o.id),spine."createdDate",spine."updatedDate"
FROM legacy.account a JOIN legacy.actor spine ON spine.id=a.id LEFT JOIN legacy."user" u ON u."accountID"=a.id
LEFT JOIN legacy.organization o ON o."accountID"=a.id
WHERE coalesce(u.id,o.id) IS NOT NULL;
INSERT INTO account(id)
SELECT a.id FROM legacy.account a JOIN entity e USING(id);
-- The zero-grant floor; this is not a migrated subscription.
SELECT assign_account_base_plans(id) FROM account;
-- The preserved hosting relation is authoritative; the current model makes it a grant.
INSERT INTO credential(actor_id,resource_id,role)
SELECT e.parent_id,a.id,'owner' FROM account a JOIN entity e USING(id);

-- Level order makes the real hierarchy guard, not a disabled FK, order the load.
DO $$ DECLARE level_number integer; BEGIN
FOR level_number IN 0..2 LOOP
  INSERT INTO entity(id,entity_type,parent_id,handle,created_at,updated_at)
  SELECT s.id,'space',coalesce(s."parentSpaceId",platform_id()),a."nameID",a."createdDate",a."updatedDate"
  FROM legacy.space s JOIN legacy.actor a USING(id) WHERE s.level=level_number;
  INSERT INTO space(id,account_id,status,sort_order,pinned,settings)
  SELECT id,CASE WHEN level=0 THEN "accountId" END,visibility,"sortOrder",pinned,etl.space_settings(id,settings::jsonb)
  FROM legacy.space WHERE level=level_number;
END LOOP; END $$;
INSERT INTO etl.profile_owner
SELECT a."profileId",a.id FROM legacy.actor a JOIN space s ON s.id=a.id;
INSERT INTO profile(entity_id,display_name,tagline,description,updated_at)
SELECT o.owner_id,p."displayName",p.tagline,p.description,p."updatedDate"
FROM etl.profile_owner o JOIN legacy.profile p ON p.id=o.source_id
WHERE NOT EXISTS(SELECT 1 FROM profile t WHERE t.entity_id=o.owner_id);

-- These declared credential rows are the current audience mechanism.
CREATE TABLE etl.audiences AS
SELECT s.id AS resource_id,a.actor_id,a.role
FROM legacy.space s CROSS JOIN (VALUES
 ('00000000-0000-0000-0000-000000000008'::uuid,'viewer'::text),
 ('00000000-0000-0000-0000-000000000009'::uuid,'registered-viewer'::text)) a(actor_id,role)
WHERE s.level=0 AND s.settings::jsonb#>>'{privacy,mode}'='public'
UNION ALL
SELECT s.id,a.actor_id,'meta-viewer'
FROM legacy.space s CROSS JOIN LATERAL jsonb_array_elements(s."platformRolesAccess"::jsonb->'roles') r
JOIN (VALUES ('anonymous','00000000-0000-0000-0000-000000000008'::uuid),
 ('registered','00000000-0000-0000-0000-000000000009'::uuid)) a(name,actor_id) ON a.name=r->>'roleName'
WHERE s.level=0 AND s.settings::jsonb#>>'{privacy,mode}'='private' AND r->'grantedPrivileges' ? 'read-about';
INSERT INTO credential(actor_id,resource_id,role) SELECT actor_id,resource_id,role FROM etl.audiences;

-- Owned callouts only: template/knowledge-base parents require separate mapping.
CREATE TABLE etl.callouts AS
SELECT c.*,s.id AS owner_id,f."profileId",f.type AS framing_type
FROM legacy.callout c JOIN legacy.collaboration co ON co."calloutsSetId"=c."calloutsSetId"
JOIN space s ON s.id=(SELECT x.id FROM legacy.space x WHERE x."collaborationId"=co.id)
JOIN legacy.callout_framing f ON f.id=c."framingId"
JOIN legacy.callout_contribution_defaults defaults ON defaults.id=c."contributionDefaultsId"
WHERE f.type='none' AND jsonb_array_length(c.settings#>'{contribution,allowedTypes}')<=1
AND coalesce(defaults."defaultDisplayName",'')='' AND coalesce(defaults."postDescription",'')=''
AND coalesce(defaults."whiteboardContent",'')='';
INSERT INTO entity(id,entity_type,parent_id,handle,created_by,created_at,updated_at)
SELECT c.id,'post',c.owner_id,c."nameID",e.id,c."createdDate",c."updatedDate"
FROM etl.callouts c LEFT JOIN entity e ON e.id=c."createdBy";
INSERT INTO post(id,content_kind,response_kind,response_policy,response_defaults,sort_order,comments_enabled)
SELECT c.id,'text',etl.response_kind(c.settings),
jsonb_build_object('who',c.settings#>>'{contribution,canAddContributions}',
 'accept_new',(c.settings#>>'{contribution,enabled}')::boolean,
 'comments_on_responses',(c.settings#>>'{contribution,commentsEnabled}')::boolean),
NULL,
c."sortOrder",(c.settings#>>'{framing,commentsEnabled}')::boolean
FROM etl.callouts c JOIN legacy.callout_contribution_defaults d ON d.id=c."contributionDefaultsId";
INSERT INTO etl.profile_owner SELECT "profileId",id FROM etl.callouts;
INSERT INTO profile(entity_id,display_name,tagline,description,updated_at)
SELECT o.owner_id,p."displayName",p.tagline,p.description,p."updatedDate"
FROM etl.profile_owner o JOIN legacy.profile p ON p.id=o.source_id
WHERE NOT EXISTS(SELECT 1 FROM profile t WHERE t.entity_id=o.owner_id);

CREATE TABLE etl.responses AS
SELECT p.*,c."calloutId",c.id AS contribution_id FROM legacy.post p
JOIN legacy.callout_contribution c ON c."postId"=p.id
JOIN post owner ON owner.id=c."calloutId" WHERE c.type='post';
INSERT INTO entity(id,entity_type,parent_id,handle,created_by,created_at,updated_at)
SELECT p.id,'post',p."calloutId",p."nameID",p."createdBy",p."createdDate",p."updatedDate"
FROM etl.responses p;
INSERT INTO post(id,content_kind,comments_enabled)
SELECT p.id,'text',p."commentsId" IS NOT NULL FROM etl.responses p;
INSERT INTO etl.profile_owner SELECT "profileId",id FROM etl.responses;
INSERT INTO profile(entity_id,display_name,tagline,description,updated_at)
SELECT o.owner_id,p."displayName",p.tagline,p.description,p."updatedDate"
FROM etl.profile_owner o JOIN legacy.profile p ON p.id=o.source_id
WHERE NOT EXISTS(SELECT 1 FROM profile t WHERE t.entity_id=o.owner_id);

-- Location is folded into its mapped owner's profile, including empty locations.
UPDATE profile t SET location=jsonb_build_object('country',l.country,'city',l.city,
 'address_line_1',l."addressLine1",'address_line_2',l."addressLine2",
 'state_or_province',l."stateOrProvince",'postal_code',l."postalCode",'geo',l."geoLocation")
FROM etl.profile_owner o JOIN legacy.profile p ON p.id=o.source_id
JOIN legacy.location l ON l.id=p."locationId" WHERE t.entity_id=o.owner_id;

-- The bucket owner changes from a profile UUID to its spine owner; retain a crosswalk.
CREATE TABLE etl.buckets AS
SELECT DISTINCT b.*,o.owner_id FROM legacy.storage_bucket b
JOIN legacy.profile p ON p."storageBucketId"=b.id
JOIN etl.profile_owner o ON o.source_id=p.id;
INSERT INTO storage_bucket(entity_id,allowed_mime,max_file_size)
SELECT owner_id,CASE WHEN coalesce("allowedMimeTypes",'')='' THEN '{}'::text[]
 ELSE string_to_array("allowedMimeTypes",',') END,"maxFileSize" FROM etl.buckets;

-- credential imports have no policy-row dependency. No legacy global role inference.
CREATE TABLE etl.credentials AS
SELECT c.*,CASE c.type WHEN 'space-member' THEN 'member' WHEN 'space-lead' THEN 'lead'
 WHEN 'space-admin' THEN 'admin' WHEN 'account-admin' THEN 'admin'
 WHEN 'organization-admin' THEN 'admin' WHEN 'organization-associate' THEN 'associate'
 WHEN 'user-self' THEN CASE WHEN c."actorId"::text=c."resourceID" THEN 'owner' END END AS new_role
FROM legacy.credential c WHERE c."resourceID" ~ '^[0-9a-fA-F-]{36}$';
SELECT etl.attempt('credential INSERT SELECT', $sql$
 INSERT INTO credential(id,actor_id,resource_id,role,created_at,expires_at)
 SELECT c.id,c."actorId",e.id,c.new_role,c."createdDate",NULL
 FROM etl.credentials c JOIN entity e ON e.id=c."resourceID"::uuid
 JOIN entity a ON a.id=c."actorId" WHERE c.new_role IS NOT NULL AND c.expires IS NULL AND c.issuer IS NULL
$sql$);

-- No object bytes were supplied. Retain source keys without a speculative URI
-- parser or an unverified external-id hash standing in for actual file content.
INSERT INTO etl.residual SELECT 'file',id,'processed object bytes and SHA3 verification absent' FROM legacy.file;
INSERT INTO etl.residual SELECT 'visual',id,'nonempty visual URI needs verified asset mapping' FROM legacy.visual WHERE uri<>'';

-- Room ownership is explicit; no inferred replacement Matrix rooms or commands.
CREATE TABLE etl.room_owners AS
SELECT "commentsId" AS room_id,id AS owner_id,'comments'::text AS kind FROM etl.callouts
UNION ALL SELECT "commentsId",id,'comments' FROM etl.responses
UNION ALL SELECT m."updatesId",s.id,'updates' FROM legacy.communication m
 JOIN legacy.community c ON c."communicationId"=m.id JOIN legacy.space s ON s."communityId"=c.id
 JOIN space target ON target.id=s.id;
CREATE INDEX ON etl.room_owners(room_id);
INSERT INTO entity(id,entity_type,parent_id,created_at,updated_at)
SELECT r.id,'room',o.owner_id,r."createdDate",r."updatedDate" FROM legacy.room r
JOIN etl.room_owners o ON o.room_id=r.id
WHERE (SELECT count(*) FROM etl.room_owners x WHERE x.room_id=r.id)=1;
INSERT INTO room(id,kind,matrix_room_id,message_count,state)
SELECT r.id,o.kind,NULL,r."messagesCount",'pending' FROM legacy.room r
JOIN etl.room_owners o ON o.room_id=r.id JOIN entity e ON e.id=r.id;

-- Five top-20 inputs cannot legally produce domain rows under the approved
-- contract. Execute their rejection mappings and retain every original source key;
-- history is not dropped and must never enter the live outbox as new deliveries.
INSERT INTO etl.residual SELECT 'in_app_notification',id,'legacy fact identity and retained-content policy unresolved' FROM legacy.in_app_notification;
INSERT INTO etl.residual SELECT 'activity',id,'legacy fact identity and retained-content policy unresolved' FROM legacy.activity;
INSERT INTO etl.residual SELECT 'license',id,'authoritative subscription/plan mapping absent' FROM legacy.license;
INSERT INTO etl.residual SELECT 'license_entitlement',id,'instance entitlement to catalog mapping absent' FROM legacy.license_entitlement;
INSERT INTO etl.residual SELECT 'role',id,'legacy role policy not translated to new evaluator configuration' FROM legacy.role;

CREATE TABLE etl.choice_set_crosswalk(source_id uuid,target_id uuid);
INSERT INTO choice_set(id,attribute_type_id,owner_entity_id,name)
SELECT f.id,a.id,s.id,'default' FROM legacy.innovation_flow f
JOIN legacy.collaboration c ON c."innovationFlowId"=f.id
JOIN legacy.space s ON s."collaborationId"=c.id JOIN space target ON target.id=s.id
JOIN attribute_type a ON a.namespace='core' AND a.name='stage';
INSERT INTO etl.choice_set_crosswalk SELECT id,id FROM choice_set;
INSERT INTO choice(id,choice_set_id,value,description,sort_order)
SELECT s.id,m.target_id,s."displayName",s.description,s."sortOrder"
FROM legacy.innovation_flow_state s JOIN etl.choice_set_crosswalk m ON m.source_id=s."innovationFlowId";
CREATE TABLE etl.stages AS
SELECT c.id AS entity_id,t.id AS tagset_id,c."classificationId" AS classification_id,v.id AS value_id
FROM etl.callouts c JOIN legacy.tagset t ON t."classificationId"=c."classificationId"
JOIN choice_set vo ON vo.owner_entity_id=c.owner_id
JOIN choice v ON v.choice_set_id=vo.id AND v.value=t.tags WHERE t.type='select-one';
UPDATE post p SET stage_id=m.value_id FROM etl.stages m WHERE m.entity_id=p.id;
UPDATE space s SET current_stage_id=v.id FROM legacy.space source
JOIN legacy.collaboration c ON c.id=source."collaborationId"
JOIN legacy.innovation_flow f ON f.id=c."innovationFlowId"
JOIN choice v ON v.choice_set_id=f.id AND v.id=f."currentStateID"
WHERE s.id=source.id;

INSERT INTO etl.outcomes(source_table,mapped,partial) VALUES
 ('actor',0,(SELECT count(*) FROM legacy.actor a JOIN entity e USING(id))),
 ('user',0,(SELECT count(*) FROM "user")),
 ('organization',0,(SELECT count(*) FROM organization)),
 ('account',0,(SELECT count(*) FROM account)),
 ('space',0,(SELECT count(*) FROM space)),
 ('profile',0,(SELECT count(DISTINCT source_id) FROM etl.profile_owner)),
 ('location',(SELECT count(DISTINCT p."locationId") FROM legacy.profile p JOIN etl.profile_owner o ON o.source_id=p.id),0),
 ('storage_bucket',0,(SELECT count(DISTINCT id) FROM etl.buckets)),
 ('callout',0,(SELECT count(*) FROM etl.callouts)),
 ('callout_framing',0,(SELECT count(DISTINCT "framingId") FROM etl.callouts)),
 ('callout_contribution_defaults',0,(SELECT count(DISTINCT "contributionDefaultsId") FROM etl.callouts)),
 ('post',(SELECT count(*) FROM etl.responses),0),
 ('callout_contribution',(SELECT count(DISTINCT contribution_id) FROM etl.responses),0),
 ('credential',(SELECT count(*) FROM credential c JOIN legacy.credential s USING(id)),0),
 ('room',0,(SELECT count(*) FROM room)),
 ('visual',(SELECT count(*) FROM legacy.visual WHERE uri=''),0),
 ('authorization_policy',0,0),
 ('in_app_notification',0,0),('activity',0,0),('license_entitlement',0,0),('license',0,0),
 ('tagset',(SELECT count(*) FROM legacy.tagset WHERE tags='')+(SELECT count(DISTINCT tagset_id) FROM etl.stages),0),
 ('classification',0,(SELECT count(DISTINCT classification_id) FROM etl.stages)),
 ('innovation_flow_state',0,(SELECT count(*) FROM choice)),('role',0,0);

