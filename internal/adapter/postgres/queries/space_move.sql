-- name: SpaceMovePlacement :one
-- Count only spaces and reuse the canonical walks.
WITH RECURSIVE origin AS MATERIALIZED (
 SELECT a.id,a.depth FROM entity_ancestors(sqlc.arg(space)::uuid) a(id,entity_type,depth) WHERE a.entity_type='space'
), target AS MATERIALIZED (
 SELECT a.id,a.depth FROM entity_ancestors(sqlc.arg(parent)::uuid) a(id,entity_type,depth) WHERE a.entity_type='space'
), subtree AS (
 -- the moved space and its subspaces through space nodes only, for the height check
 SELECT e.id,0 AS depth FROM entity e WHERE e.id=sqlc.arg(space)::uuid AND e.entity_type='space'
 UNION ALL
 SELECT c.id,s.depth+1 FROM subtree s
 CROSS JOIN LATERAL (SELECT id FROM entity WHERE entity_type='space' AND parent_id=s.id AND id<>parent_id OFFSET 0) c
)
SELECT item.parent_id AS current_parent, root.id AS source_root, root.account_id AS source_account,
 COALESCE((SELECT id FROM target ORDER BY depth DESC LIMIT 1),new_parent.id)::uuid AS destination_root,
 (SELECT max(depth) FROM origin)::integer AS old_depth,
 (SELECT count(*) FROM target)::integer AS new_depth,
 (SELECT max(depth) FROM subtree)::integer AS subtree_height,
 (SELECT max_depth FROM entity_type_allowed_hierarchy WHERE parent_type='space' AND child_type='space') AS max_depth,
 COALESCE((visibility.value).string_value,'')::text AS source_visibility,
 EXISTS (SELECT 1 FROM target WHERE id=item.id)::boolean AS cyclic
FROM entity item JOIN entity old_parent ON old_parent.id=item.parent_id AND old_parent.entity_type='space'
JOIN entity new_parent ON new_parent.id=sqlc.arg(parent)::uuid AND new_parent.entity_type IN ('space','platform')
CROSS JOIN LATERAL (SELECT id,account_id FROM space WHERE id=(SELECT id FROM origin ORDER BY depth DESC LIMIT 1) OFFSET 0) root
LEFT JOIN entity_fact visibility ON visibility.entity_id=root.id AND visibility.fact_id='visibility' AND new_parent.entity_type='platform'
WHERE item.id=sqlc.arg(space)::uuid AND item.entity_type='space'
 AND item.authoring_scope_id IS NULL AND new_parent.authoring_scope_id IS NULL AND root.account_id IS NOT NULL
 -- A space moves only into a hosted tree: a deleted space keeps no account.
 AND (new_parent.entity_type='platform' OR EXISTS(SELECT FROM space d
  WHERE d.id=(SELECT id FROM target ORDER BY depth DESC LIMIT 1) AND d.account_id IS NOT NULL));

-- name: SetSpaceMoveAccount :execrows
WITH changed AS (
 UPDATE space SET account_id=sqlc.arg(account)::uuid,updated_at=now()
 WHERE id=sqlc.arg(space)::uuid AND account_id IS NOT DISTINCT FROM sqlc.narg(previous)::uuid RETURNING id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);

-- name: ReparentSpace :execrows
-- A promotion keeps the handle unless a top-level space holds it or it is reserved there; then the handle gets the
-- first free number, as legacy's conversion did (conversion.service.ts:167-176 at 29f3090c8).
WITH moved AS (
 UPDATE entity SET parent_id=sqlc.arg(parent)::uuid,updated_at=now(),
  handle=CASE WHEN sqlc.arg(parent)::uuid=platform_id() THEN mint_handle('space',platform_id(),handle) ELSE handle END
 WHERE id=sqlc.arg(space)::uuid AND entity_type='space' AND parent_id=sqlc.arg(expected_parent)::uuid RETURNING id
)
UPDATE space SET updated_at=now(),sort_order=CASE WHEN sqlc.arg(parent)::uuid=platform_id() THEN 0
 ELSE COALESCE((SELECT min(s.sort_order)-1 FROM entity e JOIN space s ON s.id=e.id
                WHERE e.parent_id=sqlc.arg(parent)::uuid AND s.id<>moved.id),0) END
FROM moved WHERE space.id=moved.id;

-- name: SpaceMoveRoleHolders :many
-- the moved space and, across roots, its subspaces as they stand when this statement runs, through space nodes only
--, so a subspace a concurrent move committed under it is cleaned too
WITH RECURSIVE moved AS (
 SELECT sqlc.arg(space)::uuid AS id
 UNION ALL
 SELECT c.id FROM moved m CROSS JOIN LATERAL (SELECT id FROM entity WHERE entity_type='space' AND parent_id=m.id AND id<>parent_id OFFSET 0) c
 WHERE sqlc.arg(include_descendants)::boolean
), holder AS MATERIALIZED (
 SELECT c.id,c.actor_id,c.actor_type,c.expires_at FROM credential c
 WHERE c.resource_id=ANY(ARRAY(SELECT id FROM moved))
  AND (c.role::public.authz_relation IN ('member','lead') OR (NOT sqlc.arg(keep_admins)::boolean AND c.role::public.authz_relation='admin'))
)
SELECT h.id AS credential, h.actor_id AS actor,
 (h.actor_type='user' AND (h.expires_at IS NULL OR h.expires_at>now()) AND h.actor_id=ANY(ARRAY(
  -- the holders' memberships of the destination root, read once by their keys
  SELECT target.actor_id FROM credential target
  WHERE target.actor_id=ANY(ARRAY(SELECT actor_id FROM holder)) AND target.resource_id=sqlc.arg(destination_root)::uuid
   AND target.role::public.authz_relation='member' AND (target.expires_at IS NULL OR target.expires_at>now())
 )))::boolean AS destination_member
FROM holder h;

-- name: SpaceMovePendingRequests :many
-- the requests of the spaces walked as in SpaceMoveRoleHolders, read by their keys, then the open ones kept
WITH RECURSIVE moved AS (
 SELECT sqlc.arg(space)::uuid AS id
 UNION ALL
 SELECT c.id FROM moved m CROSS JOIN LATERAL (SELECT id FROM entity WHERE entity_type='space' AND parent_id=m.id AND id<>parent_id OFFSET 0) c
 WHERE sqlc.arg(include_descendants)::boolean
)
SELECT r.id,r.kind::text AS kind,r.state::text AS state FROM (SELECT id,kind,state FROM membership_request
 WHERE id=ANY(ARRAY(SELECT id FROM entity WHERE entity_type='membership_request' AND parent_id=ANY(ARRAY(SELECT id FROM moved)))) OFFSET 0) r
WHERE ((r.kind='membership_invitation' AND r.state IN ('invited','accepting'))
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
SELECT p.id, COALESCE((framing.value).string_value,p.content_kind::text)::text AS kind FROM entity e JOIN post p ON p.id=e.id
JOIN post_kind k ON k.kind=p.content_kind AND k.role IN ('content','both')
LEFT JOIN entity_fact framing ON framing.entity_id=p.id AND framing.fact_id='board_framing'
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
 ((p.entity_type='knowledge_base' AND p.parent_id=a.id) IS TRUE)::boolean AS owned_knowledge,
 COALESCE((SELECT (f.value).boolean_value FROM entity_fact f WHERE f.entity_id=p.id AND f.fact_id='contents_visible'
  AND p.entity_type='knowledge_base' AND p.parent_id=a.id),
  (SELECT (t.default_value).boolean_value FROM fact_type t WHERE t.entity_type='knowledge_base' AND t.fact_id='contents_visible'))::boolean AS contents_visible,
 COALESCE(CASE WHEN p.entity_type='space' THEN p.id END,'00000000-0000-0000-0000-000000000000')::uuid AS space,
 COALESCE((SELECT r.privilege::text FROM unnest(cfg.read_reference_privileges) r(field,control,privilege)
  WHERE r.field='knowledge' AND r.control='privilege'),'')::text AS reference_privilege
FROM agent a LEFT JOIN entity p ON p.id=a.knowledge_entity_id
JOIN entity_type_config cfg ON cfg.entity_type=a.entity_type
WHERE a.id=$1 AND a.entity_type='virtual_contributor';
