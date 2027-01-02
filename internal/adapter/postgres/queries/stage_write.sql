-- name: StageWriteSet :one
SELECT cs.id, cs.owner_entity_id, cs.settings, e.entity_type,
 s.current_stage_id,(e.entity_type='space' AND e.parent_id<>platform_id() AND t.settings->>'level' IS DISTINCT FROM '0')::boolean AS subspace
FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id
JOIN entity e ON e.id=cs.owner_entity_id LEFT JOIN post p ON p.id=e.id LEFT JOIN space s ON s.id=e.id
LEFT JOIN template t ON e.entity_type='space' AND t.id=e.parent_id
WHERE a.namespace='core' AND a.name='stage' AND cs.name='default'
 AND (e.entity_type='space' OR p.content_kind='task_board')
 AND (cs.owner_entity_id=sqlc.narg(owner)::uuid OR cs.id=(
  SELECT c.choice_set_id FROM choice c WHERE c.id=sqlc.narg(stage)::uuid));

-- name: WriteChoiceValues :many
SELECT id, value, description, sort_order, settings
FROM choice WHERE choice_set_id=sqlc.arg(set_id)::uuid;

-- name: InsertWriteChoice :exec
INSERT INTO choice(id,choice_set_id,value,description,sort_order,settings,created_by)
VALUES(sqlc.arg(id)::uuid,sqlc.arg(set_id)::uuid,sqlc.arg(value)::text,sqlc.narg(description)::text,
 sqlc.arg(sort_order)::integer,sqlc.arg(settings)::jsonb,bound_actor());

-- name: UpdateWriteChoice :exec
UPDATE choice SET value=sqlc.arg(value)::text,description=sqlc.narg(description)::text,
 settings=sqlc.arg(settings)::jsonb WHERE id=sqlc.arg(id)::uuid;

-- name: PatchWriteStage :exec
UPDATE choice SET value=COALESCE(sqlc.narg(name)::text,value),description=COALESCE(sqlc.narg(description)::text,description),
 settings=(settings||sqlc.arg(settings)::jsonb)
          -ARRAY(SELECT key FROM jsonb_each(sqlc.arg(settings)::jsonb) WHERE value='null'::jsonb)
WHERE id=sqlc.arg(id)::uuid;

-- name: PatchFirstSubspaceStage :execrows
-- A direct edit of a subspace's sidebar goes to the first phase of the space's own stage set, picked by the set's order
-- in the statement that writes it. No row is written for a space that is no subspace or has no phase.
UPDATE choice SET settings=(settings||sqlc.arg(settings)::jsonb)
          -ARRAY(SELECT key FROM jsonb_each(sqlc.arg(settings)::jsonb) WHERE value='null'::jsonb)
WHERE id=(SELECT c.id FROM choice c
 WHERE c.choice_set_id=(SELECT cs.id FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
   WHERE cs.owner_entity_id=sqlc.arg(owner)::uuid AND cs.name='default')
  AND EXISTS (SELECT FROM entity e LEFT JOIN template t ON t.id=e.parent_id
   WHERE e.id=sqlc.arg(owner)::uuid AND e.entity_type='space' AND e.parent_id<>platform_id() AND t.settings->>'level' IS DISTINCT FROM '0')
 ORDER BY c.sort_order,c.id LIMIT 1);

-- name: DeleteWriteChoices :exec
DELETE FROM choice WHERE choice_set_id=sqlc.arg(set_id)::uuid AND id=ANY(sqlc.arg(ids)::uuid[]);

-- name: ReorderWriteChoices :exec
-- A subspace's sidebars belong to ranks: position k takes the sidebar of the phase at rank k as this statement reads the set,
-- so a reorder committed after the caller read the phases still leaves each rank its own sidebar.
UPDATE choice c SET sort_order=(o.position-1)::integer,
 settings=CASE WHEN NOT sqlc.arg(subspace)::boolean THEN c.settings WHEN o.sidebar IS NULL THEN c.settings-'sidebar'
               ELSE jsonb_set(c.settings,'{sidebar}',o.sidebar) END
FROM ROWS FROM(unnest(sqlc.arg(ids)::uuid[]),unnest((SELECT array_agg(r.settings->'sidebar' ORDER BY r.sort_order,r.id) FROM choice r
  WHERE sqlc.arg(subspace)::boolean AND r.choice_set_id=sqlc.arg(set_id)::uuid))) WITH ORDINALITY o(id,sidebar,position)
WHERE c.id=o.id AND c.choice_set_id=sqlc.arg(set_id)::uuid
 AND (c.sort_order<>(o.position-1) OR (sqlc.arg(subspace)::boolean AND c.settings->'sidebar' IS DISTINCT FROM o.sidebar));

-- name: ReflowStagePosts :many
WITH changed AS (
 UPDATE post SET stage_id=sqlc.arg(destination)::uuid,updated_at=now()
 WHERE stage_id=sqlc.arg(source)::uuid RETURNING id
), current AS (
 UPDATE space SET current_stage_id=sqlc.arg(destination)::uuid,updated_at=now()
 WHERE current_stage_id=sqlc.arg(source)::uuid RETURNING id
), touched AS (
 UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed UNION ALL SELECT id FROM current)
)
SELECT id FROM changed ORDER BY id;

-- name: SelectStageForSpace :exec
UPDATE space SET current_stage_id=sqlc.arg(stage)::uuid,updated_at=now() WHERE id=sqlc.arg(space)::uuid;

-- name: TouchContentOwners :exec
UPDATE entity SET updated_at=now() WHERE id=ANY(sqlc.arg(ids)::uuid[]);

-- name: PostPlacementSet :one
-- The owning space's current phase rides along when it is one of this set's phases (the column ties it to no set).
SELECT cs.owner_entity_id,cs.id,e.entity_type,t.options,cur.id AS current_stage_id
FROM entity_ancestors(sqlc.arg(parent)::uuid) a JOIN entity e ON e.id=a.id
JOIN entity_type_config t ON t.entity_type=e.entity_type
JOIN choice_set cs ON cs.owner_entity_id=e.id JOIN attribute_type at ON at.id=cs.attribute_type_id
LEFT JOIN space s ON s.id=cs.owner_entity_id LEFT JOIN choice cur ON cur.id=s.current_stage_id AND cur.choice_set_id=cs.id
WHERE at.namespace='core' AND at.name='stage' AND cs.name='default'
ORDER BY a.depth LIMIT 1;

-- name: PollWriteSet :one
SELECT cs.id,cs.settings FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id
JOIN post p ON p.id=cs.owner_entity_id
LEFT JOIN entity_fact framing ON framing.entity_id=p.id AND framing.fact_id='board_framing'
WHERE cs.owner_entity_id=sqlc.arg(post)::uuid AND a.namespace='core' AND a.name='poll_option' AND cs.name='default'
 AND (p.content_kind='poll' OR (framing.value).string_value='poll');

-- name: ReactionChoices :many
SELECT c.id,c.value FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
JOIN attribute_type a ON a.id=cs.attribute_type_id
WHERE a.namespace='core' AND a.name='reaction'
 AND (cs.owner_entity_id=platform_id() OR cs.owner_entity_id=sqlc.arg(post)::uuid)
ORDER BY cs.owner_entity_id NULLS LAST,c.sort_order,c.id;

-- name: RemoveActorChoices :execrows
DELETE FROM label l USING choice c,choice_set cs,attribute_type a
WHERE l.entity_id=sqlc.arg(post)::uuid AND l.actor_id=bound_actor()
 AND c.id=l.value_id AND cs.id=c.choice_set_id AND a.id=cs.attribute_type_id
 AND a.namespace='core' AND a.name=sqlc.arg(choice_type)::text
 AND NOT (l.value_id=ANY(sqlc.arg(keep)::uuid[]));

-- name: AddActorChoices :execrows
INSERT INTO label(entity_id,value_id,actor_id)
SELECT sqlc.arg(post)::uuid,id,bound_actor() FROM unnest(sqlc.arg(ids)::uuid[]) id
ON CONFLICT DO NOTHING;

-- name: ClearChoiceVotes :one
WITH deleted AS (
 DELETE FROM label WHERE value_id=ANY(sqlc.arg(ids)::uuid[]) AND actor_id IS NOT NULL
 RETURNING actor_id
)
SELECT COALESCE(array_agg(DISTINCT actor_id ORDER BY actor_id),'{}')::uuid[] FROM deleted;

-- name: WriteChoiceSetSettings :exec
UPDATE choice_set SET settings=sqlc.arg(settings)::jsonb WHERE id=sqlc.arg(id)::uuid;

-- name: ActingUser :one
SELECT EXISTS(SELECT FROM entity e WHERE e.id=bound_actor() AND e.entity_type='user')::boolean;

-- name: ChoiceSetOwner :one
SELECT owner_entity_id FROM choice_set WHERE id=sqlc.arg(id)::uuid;

-- name: ChoiceOwner :one
SELECT s.owner_entity_id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id WHERE c.id=sqlc.arg(id)::uuid;
