-- name: ActivitySource :one
SELECT o.kind,o.aggregate_id,o.redelivery,o.created_at,o.payload,
       (d.options#>'{bindings,activity,retention}')::jsonb AS retention,
       COALESCE(d.options->'activity','null'::jsonb)::jsonb AS declaration
FROM outbox o JOIN attribute_type d ON d.kind='outbox' AND d.namespace||'.'||d.name=o.kind
WHERE o.id=$1;

-- name: RedactActivityPayload :one
SELECT redact_actor_facts($1::jsonb)::jsonb AS payload;

-- name: MaterializeActivity :one
WITH projection AS MATERIALIZED (
 SELECT (doc->>'id')::uuid AS id,doc->>'type' AS type,
  (doc->>'actor_id')::uuid AS actor_id,(doc->>'initiator_id')::uuid AS initiator_id,
  (doc->>'subject_id')::uuid AS subject_id,(doc->>'scope_id')::uuid AS scope_id,
  (doc->>'root_id')::uuid AS root_id,(doc->>'created_at')::timestamptz AS created_at
 FROM (SELECT to_jsonb(activity_projection(sqlc.arg(kind)::text,sqlc.arg(payload)::jsonb,sqlc.arg(outbox_id)::bigint,sqlc.narg(declaration)::jsonb))::jsonb AS doc) projected
), duplicate AS MATERIALIZED (
 SELECT 1 FROM activity a
 WHERE a.created_at=(SELECT p.created_at FROM projection p) AND a.id=(SELECT p.id FROM projection p)
), entities AS MATERIALIZED (
 SELECT e.id,e.entity_type FROM entity e WHERE e.id=ANY(ARRAY(
  SELECT unnest(ARRAY[p.actor_id,p.initiator_id,p.subject_id,p.scope_id,p.root_id]) FROM projection p))
), actor_types AS MATERIALIZED (
 SELECT c.entity_type FROM entity_type_config c
 WHERE c.is_actor AND c.entity_type=ANY(ARRAY(SELECT DISTINCT e.entity_type FROM entities e))
), references_found AS (
 SELECT array_agg(e.id) AS ids,array_agg(e.id) FILTER (WHERE c.entity_type IS NOT NULL) AS actor_ids
 FROM entities e LEFT JOIN actor_types c USING(entity_type)
), checked AS MATERIALIZED (
 SELECT p.id,p.type,p.actor_id,p.initiator_id,p.subject_id,p.scope_id,p.root_id,p.created_at,p.actor_id=ANY(payload_actor_refs(sqlc.arg(payload)::jsonb))
  AND (p.initiator_id IS NULL OR p.initiator_id=ANY(payload_actor_refs(sqlc.arg(payload)::jsonb)))
  AND p.actor_id=ANY(r.actor_ids) AND (p.initiator_id IS NULL OR p.initiator_id=ANY(r.actor_ids))
  AND p.subject_id=ANY(r.ids) AND p.scope_id=ANY(r.ids) AND p.root_id=ANY(r.ids) AS valid
 FROM projection p CROSS JOIN references_found r
), admitted AS MATERIALIZED (
 SELECT * FROM checked WHERE valid AND NOT EXISTS(SELECT 1 FROM duplicate)
  AND (sqlc.narg(max_age_seconds)::bigint IS NULL OR sqlc.arg(source_created_at)::timestamptz>=transaction_timestamp()-sqlc.narg(max_age_seconds)::bigint*interval '1 second')
), feed_path AS MATERIALIZED (
 -- Resolve the current callout's feed separately from its immutable event facts.
 SELECT array_agg(a.id ORDER BY a.depth) FILTER (WHERE a.entity_type='space') AS spaces,
        bool_or(a.entity_type='post') AS callout
 FROM admitted p JOIN entities subject ON subject.id=p.subject_id
 CROSS JOIN LATERAL entity_ancestors(CASE WHEN subject.entity_type IN ('post','document','room')
  THEN p.subject_id ELSE p.scope_id END) a
), inserted AS (
 INSERT INTO activity(id,type,actor_id,subject_id,scope_id,root_id,payload,created_at)
 SELECT p.id,p.type,p.actor_id,p.subject_id,
  CASE WHEN f.callout THEN COALESCE(f.spaces[1],p.scope_id) ELSE p.scope_id END,
  CASE WHEN f.callout THEN COALESCE(f.spaces[cardinality(f.spaces)],p.root_id) ELSE p.root_id END,
  sqlc.arg(payload)::jsonb,p.created_at
 FROM admitted p CROSS JOIN feed_path f
 ON CONFLICT(created_at,id) DO NOTHING RETURNING id
)
SELECT COALESCE((SELECT f.spaces FROM feed_path f WHERE EXISTS(SELECT 1 FROM inserted)),'{}'::uuid[])::uuid[] AS spaces,
 CASE WHEN NOT EXISTS(SELECT 1 FROM projection) THEN 'not_selected'
 WHEN EXISTS(SELECT 1 FROM duplicate) THEN 'duplicate'
 WHEN NOT COALESCE((SELECT valid FROM checked),false) THEN 'invalid'
 WHEN sqlc.narg(max_age_seconds)::bigint IS NOT NULL AND sqlc.arg(source_created_at)::timestamptz<transaction_timestamp()-sqlc.narg(max_age_seconds)::bigint*interval '1 second' THEN 'activation_age_exceeded'
 WHEN EXISTS(SELECT 1 FROM inserted) THEN 'applied'
 ELSE 'duplicate' END::text AS outcome;
