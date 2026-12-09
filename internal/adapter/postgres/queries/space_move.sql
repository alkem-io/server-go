-- name: SpaceMovePlacement :one
-- Count only spaces and reuse the canonical walks.
WITH origin AS MATERIALIZED (
 SELECT a.id,a.depth FROM entity_ancestors(sqlc.arg(space)::uuid) a(id,entity_type,depth) WHERE a.entity_type='space'
), target AS MATERIALIZED (
 SELECT a.id,a.depth FROM entity_ancestors(sqlc.arg(parent)::uuid) a(id,entity_type,depth) WHERE a.entity_type='space'
)
SELECT item.parent_id AS current_parent, root.id AS source_root, root.account_id AS source_account,
 COALESCE((SELECT id FROM target ORDER BY depth DESC LIMIT 1),new_parent.id)::uuid AS destination_root,
 (SELECT max(depth) FROM origin)::integer AS old_depth,
 (SELECT count(*) FROM target)::integer AS new_depth,
 (SELECT max(a.depth) FROM entity_subtree(item.id) a(id,entity_type,depth) WHERE a.entity_type='space')::integer AS subtree_height,
 (SELECT max_depth FROM entity_type_allowed_hierarchy WHERE parent_type='space' AND child_type='space') AS max_depth,
 COALESCE((visibility.value).string_value,'')::text AS source_visibility,
 EXISTS (SELECT 1 FROM target WHERE id=item.id)::boolean AS cyclic
FROM entity item JOIN entity old_parent ON old_parent.id=item.parent_id AND old_parent.entity_type='space'
JOIN entity new_parent ON new_parent.id=sqlc.arg(parent)::uuid AND new_parent.entity_type IN ('space','platform')
JOIN space root ON root.id=(SELECT id FROM origin ORDER BY depth DESC LIMIT 1)
LEFT JOIN entity_fact visibility ON visibility.entity_id=root.id AND visibility.fact_id='visibility' AND new_parent.entity_type='platform'
WHERE item.id=sqlc.arg(space)::uuid AND item.entity_type='space'
 AND item.authoring_scope_id IS NULL AND new_parent.authoring_scope_id IS NULL AND root.account_id IS NOT NULL;

-- name: SetSpaceMoveAccount :execrows
WITH changed AS (
 UPDATE space SET account_id=sqlc.arg(account)::uuid,updated_at=now()
 WHERE id=sqlc.arg(space)::uuid AND account_id IS NOT DISTINCT FROM sqlc.narg(previous)::uuid RETURNING id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);

-- name: ReparentSpace :execrows
WITH moved AS (
 UPDATE entity SET parent_id=sqlc.arg(parent)::uuid,updated_at=now()
 WHERE id=sqlc.arg(space)::uuid AND entity_type='space' AND parent_id=sqlc.arg(expected_parent)::uuid RETURNING id
)
UPDATE space SET updated_at=now(),sort_order=CASE WHEN sqlc.arg(parent)::uuid=platform_id() THEN 0
 ELSE COALESCE((SELECT min(s.sort_order)-1 FROM entity e JOIN space s ON s.id=e.id
                WHERE e.parent_id=sqlc.arg(parent)::uuid AND s.id<>moved.id),0) END
FROM moved WHERE space.id=moved.id;

-- name: SpaceMoveRoleHolders :many
SELECT c.id AS credential, c.actor_id AS actor,
 (c.actor_type='user' AND (c.expires_at IS NULL OR c.expires_at>now()) AND EXISTS (
  SELECT 1 FROM credential target
  WHERE target.actor_id=c.actor_id AND target.resource_id=sqlc.arg(destination_root)::uuid AND target.role::public.authz_relation='member'
   AND (target.expires_at IS NULL OR target.expires_at>now())
 ))::boolean AS destination_member
FROM entity_subtree(sqlc.arg(space)::uuid) node(id,entity_type,depth) JOIN credential c ON c.resource_id=node.id
WHERE node.entity_type='space' AND (sqlc.arg(include_descendants)::boolean OR node.depth=0)
 AND (c.role::public.authz_relation IN ('member','lead') OR (NOT sqlc.arg(keep_admins)::boolean AND c.role::public.authz_relation='admin'));

-- name: SpaceMovePendingRequests :many
SELECT r.id,r.kind::text AS kind,r.state::text AS state
FROM entity_subtree(sqlc.arg(space)::uuid) node(id,entity_type,depth)
JOIN entity e ON e.parent_id=node.id JOIN membership_request r ON r.id=e.id
WHERE node.entity_type='space' AND (sqlc.arg(include_descendants)::boolean OR node.depth=0)
 AND ((r.kind='membership_invitation' AND r.state IN ('invited','accepting'))
   OR (r.kind='membership_application' AND r.state IN ('new','approving')));

-- name: AgentKnowledgeConversion :one
-- Only a space on the VC's account can become its owned knowledge.
SELECT source.id AS source, destination.id AS destination
FROM agent a
JOIN entity e ON e.id=a.id
JOIN entity source ON source.id=a.knowledge_entity_id AND source.entity_type='space'
JOIN entity destination ON destination.parent_id=a.id AND destination.entity_type='knowledge_base'
WHERE a.id=sqlc.arg(agent)::uuid AND a.entity_type='virtual_contributor' AND a.knowledge_kind='space'
AND EXISTS (
 SELECT 1 FROM entity_ancestors(source.id) ancestor JOIN space root ON root.id=ancestor.id
 WHERE root.account_id=e.parent_id
);

-- name: KnowledgeConversionPosts :many
SELECT p.id, p.content_kind::text AS kind FROM entity e JOIN post p ON p.id=e.id
JOIN post_kind k ON k.kind=p.content_kind AND k.role IN ('content','both')
WHERE e.parent_id=sqlc.arg(source)::uuid AND p.content_kind<>'event'
ORDER BY p.sort_order,p.id;

-- name: SelectOwnedAgentKnowledge :execrows
WITH switched AS (
 UPDATE agent SET knowledge_entity_id=sqlc.arg(destination)::uuid
 WHERE id=sqlc.arg(agent)::uuid AND knowledge_kind='space' AND knowledge_entity_id=sqlc.arg(source)::uuid
 RETURNING id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM switched);

-- name: ReadAgentKnowledge :one
SELECT (CASE WHEN p.entity_type='knowledge_base' THEN 'knowledge_base' ELSE a.knowledge_kind END)::text AS kind,
 COALESCE(CASE WHEN p.entity_type='space' THEN p.id END,'00000000-0000-0000-0000-000000000000')::uuid AS space,
 COALESCE((SELECT r.privilege::text FROM unnest(cfg.read_reference_privileges) r(field,control,privilege)
  WHERE r.field='knowledge' AND r.control='privilege'),'')::text AS reference_privilege
FROM agent a LEFT JOIN entity p ON p.id=a.knowledge_entity_id
JOIN entity_type_config cfg ON cfg.entity_type=a.entity_type
WHERE a.id=$1 AND a.entity_type='virtual_contributor';
