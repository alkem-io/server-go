-- name: ReadSpaceTagOccurrences :many
-- S05: count framing and readable contributions within the same stage's authorized callouts.
WITH callout AS MATERIALIZED (
 SELECT e.id FROM entity e JOIN post p ON p.id=e.id
 WHERE e.parent_id=sqlc.arg(space)::uuid AND e.entity_type='post'
  AND (sqlc.narg(stage)::uuid IS NULL OR p.stage_id=sqlc.narg(stage)::uuid)
), occurrence_owner AS MATERIALIZED (
 SELECT id,id AS callout_id FROM callout
 UNION ALL
 SELECT e.id,c.id FROM callout c JOIN entity e ON e.parent_id=c.id
 WHERE e.id<>c.id AND e.entity_type='post'
), tags AS MATERIALIZED (
 SELECT p.id,p.callout_id,c.value FROM occurrence_owner p
 JOIN label l ON l.entity_id=p.id AND l.actor_id IS NULL
 JOIN choice c ON c.id=l.value_id
 JOIN choice_set s ON s.id=c.choice_set_id
 JOIN attribute_type t ON t.id=s.attribute_type_id AND t.namespace='core' AND t.name='tags'
), readable AS MATERIALIZED (
 SELECT a.target FROM public.authz_evaluate(ARRAY(
  SELECT ROW(id,'READ')::public.authz_demand FROM tags
  UNION SELECT ROW(callout_id,'READ')::public.authz_demand FROM tags
  UNION SELECT ROW(sqlc.arg(space)::uuid,'READ')::public.authz_demand
 ),false) a(target,privilege,allowed,proofs) WHERE a.allowed
)
SELECT t.value FROM tags t
JOIN readable parent ON parent.target=t.callout_id
JOIN readable post ON post.target=t.id
WHERE EXISTS(SELECT FROM readable owner WHERE owner.target=sqlc.arg(space)::uuid);
