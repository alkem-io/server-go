WITH owners(role_set,resource,resource_type) AS (
 SELECT c."roleSetId",s.id,'space' FROM admitted.space s JOIN admitted.community c ON c.id=s."communityId"
 UNION ALL SELECT "roleSetId",id,'organization' FROM admitted.organization
 UNION ALL SELECT "roleSetId",id,'platform' FROM admitted.platform
), requests AS (
 SELECT a.id,'membership_application' kind,a."createdDate" created_at,a."updatedDate" updated_at,a."roleSetId" role_set,
 a."userId" actor,NULL::text email,NULL::uuid creator,NULL::text message,NULL::text language,
 NULL::boolean invited_to_parent,NULL::boolean profile_created,
 CASE WHEN l.id IS NOT NULL AND l."machineState" IS NULL THEN 'new' ELSE l."machineState"::jsonb->>'value' END state,NULL::text extra,
 l.id IS NOT NULL AND l."machineState" IS NULL restored_initial
 FROM admitted.application a LEFT JOIN admitted.lifecycle l ON l.id=a."lifecycleId"
 UNION ALL SELECT i.id,'membership_invitation',i."createdDate",i."updatedDate",i."roleSetId",i."invitedActorId",NULL,
 i."createdBy",i."welcomeMessage",i."suggestedLanguage",i."invitedToParent",NULL,
 CASE WHEN l.id IS NOT NULL AND l."machineState" IS NULL THEN 'invited' ELSE l."machineState"::jsonb->>'value' END,i."extraRoles",
 l.id IS NOT NULL AND l."machineState" IS NULL
 FROM admitted.invitation i LEFT JOIN admitted.lifecycle l ON l.id=i."lifecycleId"
 UNION ALL SELECT i.id,'platform_invitation',i."createdDate",i."updatedDate",i."roleSetId",NULL,i.email,i."createdBy",
 i."welcomeMessage",i."suggestedLanguage",i."roleSetInvitedToParent",i."profileCreated",
 CASE i."profileCreated" WHEN true THEN 'archived' WHEN false THEN 'invited' END,i."roleSetExtraRoles",false FROM admitted.platform_invitation i
), addressed AS (
 SELECT r.*,o.resource,o.resource_type,s.type role_set_type,s."entryRoleName" entry_role,
 NOT EXISTS(SELECT FROM actor a WHERE a.id=r.creator) creator_absent
 FROM requests r JOIN admitted.role_set s ON s.id=r.role_set LEFT JOIN owners o ON o.role_set=s.id
), wanted AS (
 SELECT r.*,n.name,n.ordinal,
 CASE WHEN n.name='admin' AND r.role_set_type='organization' THEN 'organization-admin'
 WHEN n.name IN ('admin','member','lead') THEN 'space-'||n.name
 WHEN n.name IN ('associate','owner') THEN 'organization-'||n.name
 WHEN n.name IN ('registered','guest','anonymous') THEN 'global-'||n.name ELSE n.name END credential_type
 FROM addressed r CROSS JOIN LATERAL unnest(ARRAY[r.entry_role]||COALESCE(string_to_array(r.extra,','),'{}')) WITH ORDINALITY n(name,ordinal)
), roles AS (
 SELECT w.id request_id,w.ordinal,d.id definition_id,$1::jsonb->w.credential_type->>0 role,
 $1::jsonb->w.credential_type->>1 scope,w.resource owner_resource,w.resource_type owner_type,
 CASE WHEN $1::jsonb->w.credential_type->>1='platform' AND w.resource_type='platform' AND d.credential->>'resourceID'=''
 THEN w.resource ELSE NULLIF(d.credential->>'resourceID','')::uuid END resource,
 CASE WHEN w.ordinal=1 AND w.name='global-registered' AND w.resource_type='platform' AND $1::jsonb->w.name->>0='implicit' THEN 'implicit_entry'
 WHEN w.kind='platform_invitation' AND w.ordinal>1 AND w.name IN ('vc-campaign','beta-tester') THEN 'retired_extra' END disposition
 FROM wanted w LEFT JOIN admitted.role d ON d."roleSetId"=w.role_set AND d.name=w.name
), answers AS (
 SELECT q."applicationId" request_id,q."nvpId" source_id,n.name question,n.value,n."sortOrder" sort_order,n."updatedDate" used_at
 FROM application_questions q JOIN admitted.application a ON a.id=q."applicationId" LEFT JOIN admitted.nvp n ON n.id=q."nvpId"
), orphans AS (
 SELECT id,'membership_application' kind FROM import_classification.application WHERE class='orphaned'
 UNION ALL SELECT id,'membership_invitation' FROM import_classification.invitation WHERE class='orphaned'
 UNION ALL SELECT id,'platform_invitation' FROM import_classification.platform_invitation WHERE class='orphaned'
), forms AS (
 SELECT f.id,o.resource,o.resource_type,jsonb_build_object('description',f.description,'questions',
 COALESCE((SELECT jsonb_agg((q-'maxLength'-'sortOrder')||jsonb_build_object('max_length',q->'maxLength','sort_order',q->'sortOrder') ORDER BY ordinal)
 FROM jsonb_array_elements(f.questions::jsonb) WITH ORDINALITY x(q,ordinal)),'[]')) value
 FROM admitted.form f JOIN admitted.role_set r ON r."applicationFormId"=f.id JOIN owners o ON o.role_set=r.id
)
SELECT jsonb_build_object('forms',COALESCE((SELECT jsonb_agg(to_jsonb(f) ORDER BY id) FROM forms f),'[]'),
 'requests',COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY id) FROM addressed r),'[]'),
 'roles',COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY request_id,ordinal) FROM roles r),'[]'),
 'answers',COALESCE((SELECT jsonb_agg(to_jsonb(a)) FROM answers a),'[]'),
 'nvp_read',(SELECT count(*) FROM nvp),
 'orphan_nvp_ids',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_classification.nvp WHERE class='orphaned'),'[]'),
 'request_read',jsonb_build_object('membership_application',(SELECT count(*) FROM application),
 'membership_invitation',(SELECT count(*) FROM invitation),'platform_invitation',(SELECT count(*) FROM platform_invitation)),
 'request_orphans',COALESCE((SELECT jsonb_agg(to_jsonb(o)) FROM orphans o),'[]'),
 'dropped_names',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM admitted.platform_invitation i
 CROSS JOIN LATERAL (VALUES(i."firstName"),(i."lastName")) n(value) WHERE n.value=''),'[]'),
 'forms_read',(SELECT count(*) FROM form),
 'orphan_form_ids',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_classification.form WHERE class='orphaned'),'[]'));
