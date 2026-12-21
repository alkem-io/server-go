-- name: SpaceWriteParent :one
-- A space and its parent; the parent is a space only for a subspace.
SELECT p.id AS parent,(p.entity_type='space')::boolean AS parent_is_space
FROM entity e JOIN space s ON s.id=e.id JOIN entity p ON p.id=e.parent_id WHERE e.id=sqlc.arg(id)::uuid;

-- name: SubspaceSortOrders :many
SELECT s.id,s.sort_order FROM space s JOIN entity e ON e.id=s.id
WHERE e.parent_id=sqlc.arg(parent)::uuid AND e.id<>e.parent_id;

-- name: SetSubspacePinned :exec
WITH changed AS (UPDATE space SET pinned=sqlc.arg(pinned)::boolean,updated_at=now()
 WHERE id=sqlc.arg(id)::uuid AND pinned<>sqlc.arg(pinned)::boolean RETURNING id)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);

-- name: SetSubspaceSortOrders :exec
WITH changed AS (UPDATE space s SET sort_order=v.sort_order,updated_at=now()
 FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY AS i(id,n) JOIN unnest(sqlc.arg(orders)::integer[]) WITH ORDINALITY AS v(sort_order,n) USING(n)
 WHERE s.id=i.id RETURNING s.id)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);

-- name: TemplateSlotRule :one
SELECT t.kind::text AS kind,t.level,
 (e.entity_type=t.owner_type AND (NOT t.owner_root OR p.entity_type IN ('platform','template')))::boolean AS owned
FROM template_slot t JOIN entity e ON e.id=sqlc.arg(owner)::uuid JOIN entity p ON p.id=e.parent_id
WHERE t.slot=sqlc.arg(slot)::text AND sqlc.narg(stage)::uuid IS NULL
UNION ALL
SELECT 'post'::text,NULL::integer,true
FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
JOIN space s ON s.id=cs.owner_entity_id
WHERE sqlc.arg(slot)::text='stage' AND s.id=sqlc.arg(owner)::uuid AND c.id=sqlc.narg(stage)::uuid;

-- name: BindStageTemplateDefault :exec
INSERT INTO stage_template_default(stage_id,template_id) VALUES(sqlc.arg(stage)::uuid,sqlc.arg(template)::uuid)
ON CONFLICT (stage_id) DO UPDATE SET template_id=EXCLUDED.template_id;

-- name: ClearStageTemplateDefault :exec
DELETE FROM stage_template_default WHERE stage_id=sqlc.arg(stage)::uuid;

-- name: BindTemplateDefault :exec
INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(sqlc.arg(owner)::uuid,sqlc.arg(slot)::text,sqlc.arg(template)::uuid)
ON CONFLICT (owner_entity_id,slot) DO UPDATE SET template_id=EXCLUDED.template_id;

-- name: ClearTemplateDefault :exec
-- A row exists only while the slot is bound; clearing deletes it.
DELETE FROM template_default WHERE owner_entity_id=sqlc.arg(owner)::uuid AND slot=sqlc.arg(slot)::text;

-- name: SpaceHandleChange :one
SELECT ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(c.options->'handle_rename_requires','null'::jsonb),'[]')))::text[] AS privileges,
 (e.entity_type='space' AND e.parent_id<>platform_id() AND t.settings->>'level' IS DISTINCT FROM '0'
  AND e.handle IS DISTINCT FROM sqlc.arg(handle)::text)::boolean AS changing_subspace,
 (e.handle IS DISTINCT FROM sqlc.arg(handle)::text)::boolean AS changing
FROM entity e JOIN entity_type_config c ON c.entity_type=e.entity_type
LEFT JOIN template t ON e.entity_type='space' AND t.id=e.parent_id WHERE e.id=sqlc.arg(id)::uuid;

-- name: UpsertSpaceFacts :execrows
-- The typed settings split back into fact rows; a value outside the fact's declared
-- domain writes no row, which the caller counts.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
SELECT sqlc.arg(id)::uuid,'space',t.fact_id,v.value
FROM (SELECT b.fact_id,ROW('boolean',bv.value,NULL,NULL)::public.authz_scalar AS value
  FROM unnest(sqlc.arg(boolean_facts)::text[]) WITH ORDINALITY AS b(fact_id,n) JOIN unnest(sqlc.arg(booleans)::boolean[]) WITH ORDINALITY AS bv(value,n) USING(n)
 UNION ALL SELECT s.fact_id,ROW('string',NULL,NULL,sv.value)::public.authz_scalar
  FROM unnest(sqlc.arg(string_facts)::text[]) WITH ORDINALITY AS s(fact_id,n) JOIN unnest(sqlc.arg(strings)::text[]) WITH ORDINALITY AS sv(value,n) USING(n)) v
JOIN fact_type t ON t.fact_id::text=v.fact_id AND t.entity_type='space' AND t.value_kind=(v.value).kind
JOIN attribute_type a ON a.authz_fact_name=t.fact_id
WHERE a.authz_fact_domain IS NULL OR v.value=ANY(a.authz_fact_domain)
ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value;

-- name: TouchSpace :exec
-- Merge supplied keys into the stored settings. An explicit JSON null removes a key.
WITH changed AS (UPDATE space SET
 settings=(settings||COALESCE(sqlc.narg(settings)::jsonb,'{}'::jsonb))
          -ARRAY(SELECT key FROM jsonb_each(sqlc.narg(settings)::jsonb) WHERE value='null'::jsonb),
 updated_at=now()
 WHERE id=sqlc.arg(id)::uuid RETURNING id)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);

-- name: RenameContentRooms :exec
-- A content room's name is a synced copy of its owner's display name, written with the change.
WITH renamed AS (UPDATE profile p SET display_name=sqlc.arg(name)::text,updated_at=now()
 FROM entity e JOIN room r ON r.id=e.id
 WHERE p.entity_id=e.id AND e.parent_id=sqlc.arg(owner)::uuid AND e.id<>e.parent_id RETURNING e.id)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM renamed);

-- name: SpaceStatusEdge :one
-- The declared edge of the space machine an event takes from the space's stored status, admitted by a privilege
-- (lifecycle_transition control 'privilege'); a root space is the platform's child.
SELECT (p.entity_type='platform')::boolean AS root,COALESCE(t.to_state,'')::text AS next_state,
 COALESCE(t.privilege::text,'')::text AS privilege
FROM entity e JOIN entity p ON p.id=e.parent_id
LEFT JOIN entity_fact f ON f.entity_id=e.id AND f.fact_id='visibility'
LEFT JOIN lifecycle_transition t ON t.kind=f.machine AND t.from_state=f.state AND t.event=sqlc.arg(event)::text
 AND t.control='privilege'
WHERE e.id=sqlc.arg(id)::uuid AND e.entity_type='space';

-- name: RelocateDeletedSpace :one
-- The space moves under the tombstones node with its content. Its handle and host leave it,
-- every credential held by or on its subtree goes, and the subtree's open membership requests close with their facts.
WITH moved AS (
 UPDATE entity SET parent_id=(SELECT t.id FROM entity t WHERE t.entity_type='tombstones' AND t.parent_id=platform_id()),
  handle=NULL,updated_at=now()
 WHERE entity.id=sqlc.arg(space)::uuid
), unhosted AS (
 UPDATE space SET account_id=NULL,updated_at=now() WHERE space.id=sqlc.arg(space)::uuid
), host AS (
 DELETE FROM entity_reference WHERE owner_entity_id=sqlc.arg(space)::uuid AND role='host'
), permissions AS (
 DELETE FROM credential WHERE resource_id=ANY(sqlc.arg(ids)::uuid[]) OR actor_id=ANY(sqlc.arg(ids)::uuid[])
 RETURNING actor_id,resource_id,role
), closed AS (
 UPDATE membership_request SET state=CASE kind WHEN 'membership_application' THEN 'rejected' ELSE 'cancelled' END,
  decided_by=sqlc.arg(actor)::uuid,decided_at=transaction_timestamp()
 WHERE membership_request.id=ANY(sqlc.arg(ids)::uuid[]) AND state IN ('new','approving','invited','accepting','open')
 RETURNING membership_request.id,state
), facts AS (
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,c.state)::public.authz_scalar FROM closed c
 WHERE entity_fact.entity_id=c.id AND fact_id='lifecycle_state' RETURNING entity_fact.entity_id
), touched AS (
 UPDATE entity SET updated_at=now() WHERE entity.id IN (SELECT entity_id FROM facts)
)
-- The statement's snapshot supplies the former account and parent, and only inviter rows already held there.
SELECT space.account_id,s.parent_id::uuid AS parent_id, ARRAY(
 SELECT d.actor_id FROM permissions d JOIN credential i ON i.actor_id=d.actor_id
 WHERE d.resource_id=s.id AND d.role::public.authz_relation='admin'
  AND i.resource_id=s.parent_id AND i.resource_type='space' AND i.role::public.authz_relation='inviter'
)::uuid[] AS admins
FROM space JOIN entity s ON s.id=space.id WHERE space.id=sqlc.arg(space)::uuid;
