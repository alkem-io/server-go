-- name: NativeMessageRetry :one
SELECT COALESCE(m.id, '00000000-0000-0000-0000-000000000000')::uuid AS event_id,
       COALESCE(m.request_hash = sqlc.arg(request_hash)::bytea, false)::boolean AS matches
FROM (VALUES (sqlc.arg(retry_key)::bytea)) retry(dedupe_key)
LEFT JOIN message m ON m.dedupe_key = retry.dedupe_key;

-- name: NativeMessageSendAllowed :one
SELECT r.kind::text AS room_kind, parent.id AS owner_id, parent.entity_type::text AS owner_type,
  parent.parent_id AS container_id, COALESCE(container.entity_type::text,'')::text AS container_type,
  COALESCE(container.parent_id,parent.parent_id)::uuid AS next_id,
  (e.authoring_scope_id IS NOT NULL)::boolean AS authoring,
  COALESCE(parent.handle,'') AS owner_handle,COALESCE(container.handle,'') AS container_handle,
  COALESCE(CASE WHEN t.name='replace' THEN m.relation_id END,'00000000-0000-0000-0000-000000000000')::uuid AS replacement_root
  FROM room r JOIN entity e ON e.id = r.id JOIN entity parent ON parent.id = e.parent_id
  LEFT JOIN LATERAL (
    SELECT c.entity_type,c.parent_id,c.handle FROM entity c
    WHERE parent.entity_type='post' AND c.id=parent.parent_id OFFSET 0
  ) container ON true
  LEFT JOIN message m ON m.id = sqlc.narg(relation_target)::uuid AND m.scope_id = r.id
    AND m.tx IS DISTINCT FROM pg_current_xact_id_if_assigned() AND m.owner_actor_id IS NULL
  LEFT JOIN attribute_type t ON t.id = m.kind_id
  CROSS JOIN LATERAL (
    SELECT CASE
      WHEN split_part(r.pair_key, ':', 1)::uuid = bound_actor() THEN split_part(r.pair_key, ':', 2)::uuid
      WHEN split_part(r.pair_key, ':', 2)::uuid = bound_actor() THEN split_part(r.pair_key, ':', 1)::uuid
    END AS id
  ) recipient
  CROSS JOIN LATERAL (
    SELECT ARRAY[ROW(r.id, 'READ'::public.authz_privilege)::public.authz_demand]
      || CASE WHEN sqlc.arg(event_kind)::text = 'redaction' AND m.sender_id = bound_actor()
        THEN ARRAY[]::public.authz_demand[]
        ELSE ARRAY[ROW(r.id, sqlc.arg(privilege)::public.authz_privilege)::public.authz_demand] END
      || CASE WHEN r.kind = 'direct' AND recipient.id IS NOT NULL AND sqlc.arg(event_kind)::text <> 'redaction'
        THEN ARRAY[ROW(recipient.id, 'CREATE_MESSAGE'::public.authz_privilege)::public.authz_demand]
        ELSE ARRAY[]::public.authz_demand[] END
      || CASE WHEN sqlc.arg(event_kind)::text IN ('media', 'replace')
        THEN ARRAY[ROW(r.id, 'CONTRIBUTE'::public.authz_privilege)::public.authz_demand]
        ELSE ARRAY[]::public.authz_demand[] END AS demands
  ) admission
  WHERE r.id = sqlc.arg(room)::uuid
    AND (r.kind NOT IN ('direct', 'group') OR parent.entity_type = 'messaging')
    AND (r.kind <> 'direct' OR recipient.id IS NOT NULL)
    AND (sqlc.narg(relation_target)::uuid IS NULL OR (
      t.namespace = 'native' AND t.options->>'channel' = 'timeline'
      AND CASE sqlc.arg(event_kind)::text
        WHEN 'redaction' THEN t.name IN ('text', 'media', 'reaction') OR (
          t.name='replace' AND m.relation_kind='replace' AND EXISTS (
            SELECT FROM LATERAL (
              SELECT original.kind_id, original.sender_id, original.scope_id, original.owner_actor_id
              FROM message original WHERE original.id=m.relation_id OFFSET 0
            ) original JOIN attribute_type orig ON orig.id=original.kind_id
            WHERE original.scope_id=r.id AND original.owner_actor_id IS NULL
              AND original.sender_id=m.sender_id AND orig.namespace='native' AND orig.name='text'
          )
        )
        WHEN 'reaction' THEN NOT message_redacted(m.id)
        WHEN 'replace' THEN t.name = 'text' AND m.sender_id = bound_actor() AND NOT message_redacted(m.id)
        ELSE t.name IN ('text', 'media') AND m.payload ? 'body' AND NOT message_redacted(m.id)
      END
    ))
    AND (sqlc.narg(thread_root)::uuid IS NULL OR EXISTS (
      SELECT FROM message root JOIN attribute_type rt ON rt.id = root.kind_id
      WHERE root.id = sqlc.narg(thread_root)::uuid AND root.scope_id = r.id
        AND root.tx IS DISTINCT FROM pg_current_xact_id_if_assigned() AND root.reply_root_id IS NULL
        AND rt.namespace = 'native' AND rt.name IN ('text', 'media')
        AND COALESCE(root.relation_kind, 'reply') = 'reply'
    ))
    AND (SELECT count(*) FROM public.authz_evaluate(admission.demands, false) verdict WHERE verdict.allowed)
        = cardinality(admission.demands);

-- name: NativeMessageReactionExists :one
SELECT EXISTS (
  SELECT FROM message m
  WHERE m.relation_id = sqlc.arg(target)::uuid AND m.scope_id = sqlc.arg(room)::uuid
    AND m.relation_kind = 'reaction' AND m.sender_id = bound_actor()
    AND (m.payload->>'key') COLLATE "C" = sqlc.arg(reaction_key)::text
    AND NOT message_redacted(m.id)
)::boolean AS duplicate;

-- name: InsertNativeMessage :one
-- The sender is the transaction's actor, except the VC whose notice a conversation reset posts. A reaction or edit
-- names the root of its chain: its target's root, else the target's thread root, else the target.
WITH candidate AS MATERIALIZED (
 SELECT t.id, (sqlc.narg(invocation)::uuid IS NULL OR EXISTS (
  SELECT FROM (
   SELECT id,target_id,agent_id,status,created_at FROM ai_invocation
   WHERE id>=sqlc.narg(invocation)::uuid ORDER BY id LIMIT 1
  ) i LEFT JOIN room_agent b ON b.room_id=i.target_id
  WHERE i.id=sqlc.narg(invocation)::uuid AND i.target_id=sqlc.arg(room)::uuid
    AND i.agent_id=bound_actor() AND i.status='done' AND i.created_at>COALESCE(b.reset_at,'-infinity')
 ))::boolean AS invocation_allowed
 FROM attribute_type t WHERE t.namespace='native' AND t.name=sqlc.arg(event_kind)::text AND t.kind='message'
), inserted AS (
INSERT INTO message(scope_id, kind_id, sender_id, state_key, relation_id, relation_kind, reply_root_id, relation_root_id, payload,
                    dedupe_key, request_hash, transaction_id, media_file_id, media_locator_id, origin_server_ts)
SELECT sqlc.arg(room)::uuid, t.id, COALESCE(sqlc.narg(sender)::uuid, bound_actor()), sqlc.narg(state_key)::text,
       sqlc.narg(relation_target)::uuid, sqlc.narg(relation_kind)::text, sqlc.narg(thread_root)::uuid,
       (SELECT COALESCE(target.relation_root_id, target.reply_root_id, target.id) FROM message target
        WHERE target.id = sqlc.narg(relation_target)::uuid AND sqlc.narg(relation_kind)::text IN ('reaction', 'replace')),
       sqlc.arg(payload)::jsonb,
       sqlc.arg(retry_key)::bytea, sqlc.arg(request_hash)::bytea, sqlc.narg(transaction_id)::text,
       sqlc.narg(media_file)::uuid, sqlc.narg(media_locator)::uuid,
       greatest(floor(extract(epoch FROM now())*1000)::bigint,
                (SELECT max(m.origin_server_ts)+1 FROM message m WHERE m.scope_id=sqlc.arg(room)::uuid))
FROM candidate t WHERE t.invocation_allowed
ON CONFLICT (dedupe_key) DO NOTHING
RETURNING id, origin_server_ts
)
SELECT id,origin_server_ts,false AS invocation_stale FROM inserted
UNION ALL
SELECT '00000000-0000-0000-0000-000000000000'::uuid,0::bigint,true FROM candidate WHERE NOT invocation_allowed;

-- name: DeleteNativeRelationsBelow :execrows
-- A redacted or scrubbed reply, reaction or edit hides everything below it, so its transaction removes those rows: the
-- reactions and edits below it at every level, their redactions and whatever relates to those. The message itself and
-- its own redactions stay, the stub clients show; a chain root keeps its relations, which stay readable as before.
WITH RECURSIVE below(id) AS (
  SELECT child.id FROM unnest(sqlc.arg(targets)::uuid[]) AS requested(id)
  CROSS JOIN LATERAL (
    SELECT target.id FROM message target WHERE target.id = requested.id
      AND (target.reply_root_id IS NOT NULL OR target.relation_kind IN ('reaction', 'replace')) OFFSET 0
  ) target
  CROSS JOIN LATERAL (
    SELECT m.id FROM message m WHERE m.relation_id = target.id AND m.relation_kind IN ('reaction', 'replace') OFFSET 0
  ) child
  UNION
  SELECT child.id FROM below
  CROSS JOIN LATERAL (
    SELECT m.id FROM message m WHERE m.relation_id = below.id AND m.relation_kind IN ('reaction', 'replace', 'redaction') OFFSET 0
  ) child
)
DELETE FROM message WHERE id = ANY(ARRAY(SELECT id FROM below));

-- name: RecordNativeMessageText :exec
UPDATE room SET message_count = message_count + 1,
  last_message_at = greatest(last_message_at, to_timestamp(sqlc.arg(origin_ms)::bigint / 1000.0))
WHERE id = sqlc.arg(room)::uuid;

-- name: RecordNativeMessageTextWithActivity :many
-- Follow only the part of the room path that admission did not already read.
WITH RECURSIVE updated AS (
  UPDATE room SET message_count = message_count + 1,
    last_message_at = greatest(last_message_at, to_timestamp(sqlc.arg(origin_ms)::bigint / 1000.0))
  WHERE id = sqlc.arg(room)::uuid RETURNING id
), tail AS (
  SELECT p.id,p.parent_id,p.entity_type::text AS entity_type,COALESCE(p.handle,'') AS handle,
    CASE WHEN sqlc.arg(container_type)::text = '' THEN 1 ELSE 2 END AS depth
  FROM (SELECT FROM updated WHERE sqlc.arg(container_type)::text = '' OR sqlc.arg(container)::uuid <> sqlc.arg(next)::uuid OFFSET 0) u
  CROSS JOIN LATERAL (
    SELECT id,parent_id,entity_type,handle FROM entity WHERE id=sqlc.arg(next)::uuid OFFSET 0
  ) p
  UNION ALL
  SELECT p.id,p.parent_id,p.entity_type::text,COALESCE(p.handle,''),a.depth+1
  FROM tail a CROSS JOIN LATERAL (
    SELECT id,parent_id,entity_type,handle FROM entity WHERE id=a.parent_id AND a.id<>a.parent_id OFFSET 0
  ) p
), path AS MATERIALIZED (
  SELECT sqlc.arg(owner)::uuid AS id,sqlc.arg(owner_type)::text AS entity_type,sqlc.arg(owner_handle)::text AS handle,0 AS depth FROM updated
  UNION ALL
  SELECT sqlc.arg(container)::uuid,sqlc.arg(container_type)::text,sqlc.arg(container_handle)::text,1 FROM updated
  WHERE sqlc.arg(container_type)::text <> ''
  UNION ALL
  SELECT id,entity_type,handle,depth FROM tail
), post_ids AS (
  SELECT ARRAY(SELECT a.id FROM path a WHERE a.entity_type='post' AND (a.depth=0 OR sqlc.arg(report)::boolean)) AS ids
), posts AS MATERIALIZED (
  SELECT p.id,p.content_kind FROM post p WHERE p.id=ANY((SELECT ids FROM post_ids)::uuid[])
), states AS MATERIALIZED (
  SELECT f.entity_id,f.state FROM entity_fact f WHERE f.fact_id='draft_filter' AND f.entity_id=ANY((SELECT ids FROM post_ids)::uuid[])
)
SELECT a.id::uuid AS id,a.entity_type,a.handle,COALESCE(p.content_kind::text,'')::text AS post_kind,
  COALESCE(f.state,'')::text AS post_state,COALESCE(pr.display_name,'')::text AS display_name
FROM path a LEFT JOIN posts p ON p.id=a.id LEFT JOIN states f ON f.entity_id=a.id
LEFT JOIN LATERAL (
 SELECT display_name FROM profile WHERE entity_id=a.id AND sqlc.arg(report)::boolean OFFSET 0
) pr ON true
ORDER BY a.depth;

-- name: RecordNativeMessageRedaction :one
WITH removed AS (
  UPDATE room r SET message_count = message_count - 1
  FROM message m JOIN attribute_type t ON t.id = m.kind_id
  WHERE r.id = sqlc.arg(room)::uuid AND m.scope_id = r.id AND m.id = sqlc.arg(target)::uuid
    AND t.namespace = 'native' AND t.name IN ('text', 'media')
    AND NOT EXISTS (
      SELECT FROM message redaction WHERE redaction.relation_id = m.id AND redaction.relation_kind = 'redaction'
        AND redaction.id <> sqlc.arg(redaction)::uuid
    )
  RETURNING r.last_message_at = to_timestamp(m.origin_server_ts / 1000.0) AS was_latest
)
SELECT EXISTS(SELECT FROM removed)::boolean AS removed,
       COALESCE((SELECT was_latest FROM removed), false)::boolean AS was_latest;

-- name: RefreshNativeRoomLastMessage :exec
UPDATE room r SET last_message_at = (
  SELECT to_timestamp(m.origin_server_ts / 1000.0)
  FROM message m
  WHERE m.scope_id = r.id AND m.owner_actor_id IS NULL
    AND m.kind_id=ANY(ARRAY(SELECT id FROM attribute_type WHERE namespace='native' AND name IN ('text','media')))
    AND NOT message_redacted(m.id)
  ORDER BY m.origin_server_ts DESC LIMIT 1
)
WHERE r.id = sqlc.arg(room)::uuid;
