-- name: NativeSyncConversationSnapshot :one
SELECT (pg_control_system()).system_identifier::bigint AS system_identifier,
       (pg_control_checkpoint()).timeline_id::bigint AS timeline_id,
       pg_current_snapshot()::text AS snapshot;

-- name: NativeSyncConversationLeaves :many
-- Report the viewer's departure from a room the device was served, only until its writing transaction is in the
-- client's snapshot. Direct and group rooms exist only under the messaging umbrella.
SELECT DISTINCT ON (m.scope_id) m.id, m.scope_id, m.origin_server_ts, m.sender_id, m.state_key, m.payload
FROM (SELECT DISTINCT unnest(sqlc.arg(served)::uuid[]) AS id) served
CROSS JOIN LATERAL (SELECT r.id FROM room r WHERE r.id = served.id AND r.kind IN ('direct', 'group') OFFSET 0) r
CROSS JOIN LATERAL (
  SELECT m.* FROM message m JOIN attribute_type t ON t.id = m.kind_id
  WHERE m.scope_id = r.id AND t.namespace = 'native' AND t.name = 'member' AND t.kind = 'message'
    AND m.owner_actor_id IS NULL AND m.state_key = bound_actor()::text
    AND m.tx >= pg_snapshot_xmin(sqlc.arg(previous_snapshot)::text::pg_snapshot)
  OFFSET 0
) m
WHERE m.payload ->> 'membership' IN ('leave', 'ban')
  AND NOT pg_visible_in_snapshot(m.tx, sqlc.arg(previous_snapshot)::text::pg_snapshot)
  AND NOT EXISTS (
    SELECT FROM credential c WHERE c.resource_id = m.scope_id AND c.actor_id = bound_actor() AND c.role::text IN ('member','admin')
      AND (c.expires_at IS NULL OR c.expires_at > now())
  )
ORDER BY m.scope_id, m.origin_server_ts DESC;

-- name: NativeSyncChangedRooms :many
-- The rooms with a message or read marker row the client's snapshot does not show. Timelines and markers after that
-- snapshot come only from such rows, so no other room has any. Another actor's private row or marker is not this
-- reader's. Each table is probed per room through its (room, tx) index.
SELECT r.id::uuid AS room_id
FROM (SELECT DISTINCT unnest(sqlc.arg(rooms)::uuid[]) AS id) r
WHERE EXISTS (
  SELECT FROM message m
  WHERE m.scope_id = r.id AND m.tx >= pg_snapshot_xmin(sqlc.arg(previous_snapshot)::text::pg_snapshot)
    AND NOT pg_visible_in_snapshot(m.tx, sqlc.arg(previous_snapshot)::text::pg_snapshot)
    AND (m.owner_actor_id IS NULL OR m.owner_actor_id = bound_actor())
)
UNION
SELECT r.id::uuid AS room_id
FROM (SELECT DISTINCT unnest(sqlc.arg(rooms)::uuid[]) AS id) r
WHERE EXISTS (
  SELECT FROM read_marker mark
  WHERE mark.room_id = r.id AND mark.tx >= pg_snapshot_xmin(sqlc.arg(previous_snapshot)::text::pg_snapshot)
    AND NOT pg_visible_in_snapshot(mark.tx, sqlc.arg(previous_snapshot)::text::pg_snapshot)
    AND (mark.kind = 'receipt' OR mark.reader_id = bound_actor())
);

-- name: NativeSyncConversationScope :many
-- The reader's direct and group rooms, from the live credentials the projection's conversation scope starts from, each
-- with a direct room's pair key and whether a change mark (MarkRoomChanges) is after the client's snapshot. A sliding
-- read also gets each room's activity, its list place, as NativeSyncConversationRooms computes it, so a kept room needs
-- no recorded one (#22); a classic read probes neither the messages nor, through the null key, the room's entity.
SELECT DISTINCT r.id::uuid AS room_id, COALESCE(CASE WHEN r.kind = 'direct' THEN r.pair_key END, '')::text AS pair_key,
       COALESCE(NOT pg_visible_in_snapshot(r.change_tx, sqlc.arg(previous_snapshot)::text::pg_snapshot), false)::boolean AS marked,
       COALESCE(latest.origin_server_ts, floor(extract(epoch FROM e.created_at)*1000)::bigint, 0)::bigint AS activity
FROM credential c
CROSS JOIN LATERAL (
  SELECT r.id, r.kind, r.pair_key, r.change_tx FROM room r WHERE r.id = c.resource_id AND r.kind IN ('direct', 'group') OFFSET 0
) r
LEFT JOIN LATERAL (
  SELECT m.origin_server_ts FROM message m
  WHERE sqlc.arg(sliding)::boolean AND m.scope_id=r.id AND m.owner_actor_id IS NULL
    AND m.kind_id=ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.namespace='native' AND t.options->>'channel'='timeline'))
  ORDER BY m.origin_server_ts DESC LIMIT 1
) latest ON true
LEFT JOIN entity e ON e.id = CASE WHEN sqlc.arg(sliding)::boolean AND latest.origin_server_ts IS NULL THEN r.id END
WHERE c.actor_id = bound_actor() AND c.resource_type = 'room' AND c.role::text IN ('member', 'admin')
  AND (c.expires_at IS NULL OR c.expires_at > now());

-- name: MarkRoomChanges :exec
-- A write that changes what a sync shows of a direct or group room without a message row marks the room in its own
-- transaction: each named entity that is such a room, and each such room that shows a named actor, where it holds a
-- role or where its ban, which outlives the role, names it (NativeRosterCandidates). A continuing sync reads again only
-- the rooms with a row or a mark its position does not show (#325, #22). The mark wakes no sync. A profile patch, the
-- avatar slot writer and parking mark the same rooms in their own statement, so they cost no statement more.
UPDATE room r SET change_tx = pg_current_xact_id()
FROM (
  SELECT unnest(sqlc.arg(entities)::uuid[]) AS id
  UNION
  SELECT c.resource_id FROM credential c
  WHERE c.actor_id = ANY(sqlc.arg(entities)::uuid[]) AND c.resource_type = 'room' AND c.role::text IN ('member', 'admin')
  UNION
  SELECT m.scope_id FROM message m
  WHERE m.state_key = ANY(sqlc.arg(entities)::uuid[]::text[]) AND m.owner_actor_id IS NULL AND m.payload->>'membership' = 'ban'
    AND m.kind_id = ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.namespace = 'native' AND t.kind = 'message' AND t.name = 'member'))
) marked
WHERE r.id = marked.id AND r.kind IN ('direct', 'group');

-- name: NativeSyncConversationTimeline :many
-- The caller supplies only rooms authorized in this same read transaction. A write's transaction ID and retry key
-- leave only for the reader's own rows.
SELECT event.id, event.scope_id, event.origin_server_ts, event.kind, event.sender_id, event.state_key,
       event.relation_id, event.relation_kind, event.reply_root_id,
       event.redacted, event.payload, event.file_id, event.locator_id,
       event.mime, event.size, event.content_metadata, event.name,
       COALESCE(CASE WHEN event.sender_id = (SELECT bound_actor()) THEN event.transaction_id END, '')::text AS transaction_id,
       (CASE WHEN event.sender_id = (SELECT bound_actor()) THEN event.dedupe_key END)::bytea AS retry_key,
       (sqlc.narg(live_snapshot)::text IS NOT NULL
         AND NOT pg_visible_in_snapshot(event.tx, sqlc.narg(live_snapshot)::text::pg_snapshot))::boolean AS live
FROM ROWS FROM(unnest(sqlc.arg(rooms)::uuid[]),unnest(sqlc.narg(room_limits)::bigint[]),unnest(sqlc.narg(fresh_windows)::boolean[]))
 AS room(id,event_limit,fresh)
CROSS JOIN LATERAL (
  SELECT m.id, m.scope_id, m.origin_server_ts, m.tx, t.name AS kind, m.sender_id, m.state_key,
         m.relation_id, m.relation_kind, m.reply_root_id,
         deletion.redacted::boolean AS redacted,
         (CASE WHEN NOT deletion.redacted THEN m.payload END)::jsonb AS payload,
         COALESCE(media.file_id, '00000000-0000-0000-0000-000000000000')::uuid AS file_id,
         COALESCE(CASE WHEN media.file_id IS NULL THEN NULL ELSE m.media_locator_id END, '00000000-0000-0000-0000-000000000000')::uuid AS locator_id,
         COALESCE(media.mime, '')::text AS mime,
         COALESCE(media.size, 0)::bigint AS size,
         media.content_metadata,
         COALESCE(media.name, '')::text AS name,
         m.transaction_id, m.dedupe_key
  FROM (
    -- After a position, only rows its snapshot does not show: a tx range, not a walk back through the history.
    SELECT * FROM message m WHERE m.scope_id = room.id AND m.owner_actor_id IS NULL
      AND sqlc.narg(previous_snapshot)::text IS NOT NULL AND room.fresh IS NOT TRUE
      AND m.tx >= pg_snapshot_xmin(sqlc.narg(previous_snapshot)::text::pg_snapshot)
    UNION ALL
    SELECT * FROM message m WHERE m.scope_id = room.id AND m.owner_actor_id IS NULL
      AND (sqlc.narg(previous_snapshot)::text IS NULL OR room.fresh IS TRUE)
  ) m
  JOIN attribute_type t ON t.id = m.kind_id
  CROSS JOIN LATERAL (
    SELECT CASE WHEN t.name IN ('text', 'media', 'replace')
                     AND m.payload = jsonb_build_object('refs', m.payload->'refs') THEN true
                ELSE message_redacted(m.id) END AS redacted
  ) deletion
  LEFT JOIN LATERAL (
    SELECT f.id AS file_id, f.mime, f.size, f.content_metadata, f.name
    FROM file f JOIN link l ON l.file_id = f.id
    WHERE t.name = 'media' AND NOT deletion.redacted
      AND f.id = m.media_file_id AND f.attachment_state <> 'deleted'
      -- the message's own MXC link of this room: the keys prove existence only, not the binding
      AND l.id = m.media_locator_id AND l.owner_entity_id = m.scope_id AND l.role = public.link_protocol_role('mxc')
      AND m.media_file_id = (m.payload->>'file_id')::uuid
      AND m.media_locator_id = (m.payload->>'locator_id')::uuid
  ) media ON true
  WHERE t.namespace = 'native' AND t.options->>'channel' = 'timeline'
    AND (sqlc.narg(event_ids)::uuid[] IS NULL OR m.id = ANY(sqlc.narg(event_ids)::uuid[]))
    AND (sqlc.narg(previous_snapshot)::text IS NULL OR room.fresh IS TRUE
      OR NOT pg_visible_in_snapshot(m.tx, sqlc.narg(previous_snapshot)::text::pg_snapshot))
    AND (sqlc.narg(before_ts)::bigint IS NULL OR m.origin_server_ts < sqlc.narg(before_ts)::bigint)
  ORDER BY m.origin_server_ts DESC
  LIMIT COALESCE(room.event_limit,sqlc.arg(limit_per_room)::bigint)
) event
ORDER BY room.id, event.origin_server_ts DESC;

-- name: NativeMatrixPreferences :many
WITH kinds AS MATERIALIZED (
  SELECT t.id,t.name FROM attribute_type t WHERE t.namespace='native' AND t.kind='actor_state'
  AND ((sqlc.arg(preferences)::boolean AND t.name IN ('breadcrumbs','recent_emoji','web_settings','chat_presence','chat_folders','device_notifications'))
    -- with the account push rules, which a sync counts under and renders with the room levels (#375)
    OR ((sqlc.arg(global_tags)::boolean OR cardinality(sqlc.narg(tag_rooms)::uuid[])>0) AND t.name IN ('room_tags','marked_unread','push_rules')))
), keys AS (
  SELECT k.id,k.name,CASE WHEN k.name='device_notifications' THEN sqlc.arg(device)::text ELSE '' END AS state_key
  FROM kinds k WHERE k.name NOT IN ('room_tags','marked_unread')
)
SELECT k.name,NULL::uuid AS room,a.value FROM keys k
CROSS JOIN LATERAL (
  SELECT a.value FROM entity_actor_attribute a WHERE a.entity_id=bound_actor() AND a.actor_id=bound_actor()
    AND a.attribute_type_id=k.id AND a.state_key=k.state_key OFFSET 0
) a
UNION ALL
-- Room account data (tags, marked unread): every room's for a read of all tagged rooms,
SELECT k.name,a.state_key::uuid AS room,a.value
FROM kinds k
JOIN entity_actor_attribute a ON a.entity_id=bound_actor() AND a.actor_id=bound_actor() AND a.attribute_type_id=k.id
WHERE k.name IN ('room_tags','marked_unread') AND sqlc.arg(global_tags)::boolean
UNION ALL
-- else the named rooms', matched in the index condition, so each kind is read once however many rooms are named.
SELECT k.name,a.state_key::uuid AS room,a.value
FROM kinds k
JOIN entity_actor_attribute a ON a.entity_id=bound_actor() AND a.actor_id=bound_actor() AND a.attribute_type_id=k.id
  AND a.state_key=ANY(sqlc.narg(tag_rooms)::uuid[]::text[])
WHERE k.name IN ('room_tags','marked_unread') AND NOT sqlc.arg(global_tags)::boolean
UNION ALL
SELECT 'room_tags',NULL::uuid,NULL::jsonb
WHERE (sqlc.arg(global_tags)::boolean OR cardinality(sqlc.narg(tag_rooms)::uuid[])>0)
  AND NOT EXISTS(SELECT FROM kinds k WHERE k.name='room_tags')
ORDER BY 1,2;

-- name: NativeMatrixPreferenceBinding :one
SELECT id FROM attribute_type
WHERE namespace = 'native' AND kind = 'actor_state' AND name = sqlc.arg(name)::text;

-- name: SetNativeMatrixPreference :exec
INSERT INTO entity_actor_attribute (entity_id, actor_id, attribute_type_id, state_key, value, updated_at)
VALUES (bound_actor(), bound_actor(), sqlc.arg(kind)::uuid, sqlc.arg(state_key)::text, sqlc.arg(value)::jsonb, now())
ON CONFLICT (entity_id, actor_id, attribute_type_id, state_key)
DO UPDATE SET value = EXCLUDED.value, updated_at = now();

-- name: NativeSyncThreadRoots :many
SELECT root.id, max(reply.origin_server_ts)::bigint AS latest_ts
FROM message reply
JOIN message root ON root.id = reply.reply_root_id AND root.scope_id = reply.scope_id
WHERE reply.scope_id = sqlc.arg(room_id)::uuid AND reply.owner_actor_id IS NULL
  AND reply.reply_root_id IS NOT NULL
  AND NOT message_redacted(reply.id)
  AND reply.payload IS DISTINCT FROM jsonb_build_object('refs', reply.payload->'refs')
GROUP BY root.id, root.sender_id
HAVING (NOT sqlc.arg(participated)::boolean OR root.sender_id = bound_actor()
        OR bool_or(reply.sender_id = bound_actor()))
  AND (sqlc.narg(before_ts)::bigint IS NULL OR max(reply.origin_server_ts) < sqlc.narg(before_ts)::bigint)
ORDER BY latest_ts DESC
LIMIT sqlc.arg(page_size)::bigint;

-- name: NativeSyncConversationEventPosition :one
SELECT m.origin_server_ts
FROM message m JOIN attribute_type t ON t.id = m.kind_id
WHERE m.id = sqlc.arg(event_id)::uuid AND m.scope_id = sqlc.arg(room_id)::uuid
  AND m.owner_actor_id IS NULL AND t.namespace = 'native' AND t.options->>'channel' = 'timeline';

-- name: NativeSyncConversationNeighbors :many
WITH before AS (
  SELECT m.id, m.origin_server_ts
  FROM message m JOIN attribute_type t ON t.id = m.kind_id
  WHERE m.scope_id = sqlc.arg(room_id)::uuid AND m.origin_server_ts < sqlc.arg(position)::bigint
    AND m.owner_actor_id IS NULL AND t.namespace = 'native' AND t.options->>'channel' = 'timeline'
  ORDER BY m.origin_server_ts DESC
  LIMIT sqlc.arg(before_count)::bigint
), after AS (
  SELECT m.id, m.origin_server_ts
  FROM message m JOIN attribute_type t ON t.id = m.kind_id
  WHERE m.scope_id = sqlc.arg(room_id)::uuid AND m.origin_server_ts > sqlc.arg(position)::bigint
    AND m.owner_actor_id IS NULL AND t.namespace = 'native' AND t.options->>'channel' = 'timeline'
    AND (sqlc.narg(previous_snapshot)::text IS NULL
         OR NOT pg_visible_in_snapshot(m.tx, sqlc.narg(previous_snapshot)::text::pg_snapshot))
  ORDER BY m.origin_server_ts
  LIMIT sqlc.arg(after_count)::bigint
), neighbors AS (
  SELECT * FROM before
  UNION ALL
  SELECT * FROM after
)
SELECT id, origin_server_ts FROM neighbors
ORDER BY CASE WHEN origin_server_ts < sqlc.arg(position)::bigint THEN origin_server_ts END DESC NULLS LAST,
         origin_server_ts ASC;

-- name: NativeSyncEventRelations :many
WITH RECURSIVE relation_tree(id, origin_server_ts, rel, depth) AS (
  SELECT sqlc.arg(event_id)::uuid, 0::bigint, ''::text, 0
  UNION ALL
  SELECT child.id, child.origin_server_ts, child.rel, parent.depth + 1
  FROM relation_tree parent
  CROSS JOIN LATERAL (
    SELECT m.id, m.origin_server_ts, 'thread'::text AS rel, m.scope_id, m.owner_actor_id, m.payload
    FROM message m WHERE m.reply_root_id = parent.id
    UNION ALL
    SELECT m.id, m.origin_server_ts, m.relation_kind, m.scope_id, m.owner_actor_id, m.payload
    FROM message m WHERE m.relation_id = parent.id AND m.relation_kind IN ('reaction', 'replace')
  ) child
  WHERE parent.depth < sqlc.arg(depth)::integer AND child.scope_id = sqlc.arg(room_id)::uuid
    AND child.owner_actor_id IS NULL AND NOT message_redacted(child.id)
    AND child.payload IS DISTINCT FROM jsonb_build_object('refs', child.payload->'refs')
)
SELECT id, origin_server_ts FROM relation_tree
WHERE depth > 0 AND rel = ANY(sqlc.arg(kinds)::text[])
  AND (sqlc.narg(from_ts)::bigint IS NULL
    OR CASE WHEN sqlc.arg(forward)::boolean THEN origin_server_ts > sqlc.narg(from_ts)::bigint
           ELSE origin_server_ts < sqlc.narg(from_ts)::bigint END)
ORDER BY CASE WHEN sqlc.arg(forward)::boolean THEN origin_server_ts END,
         CASE WHEN NOT sqlc.arg(forward)::boolean THEN origin_server_ts END DESC
LIMIT sqlc.arg(page_size)::bigint;

-- name: NativeSyncLatestEdit :one
-- The newest unredacted edit of an event by its relation key: the replies and reactions of a thread root are never visited.
SELECT e.id FROM message e
WHERE e.relation_id = sqlc.arg(event_id)::uuid AND e.relation_kind = 'replace' AND e.scope_id = sqlc.arg(room_id)::uuid
  AND e.owner_actor_id IS NULL AND e.payload IS DISTINCT FROM jsonb_build_object('refs', e.payload->'refs')
  AND NOT message_redacted(e.id)
ORDER BY e.origin_server_ts DESC
LIMIT 1;

-- name: NativeSyncRelationBundles :many
SELECT root.id,
       COALESCE(threads.latest_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS latest_id,
       COALESCE(threads.reply_count, 0)::integer AS reply_count,
       (root.sender_id IS NOT DISTINCT FROM bound_actor() OR COALESCE(threads.participated, false))::boolean AS participated,
       COALESCE(reactions.key, '')::text AS reaction_key,
       COALESCE(reactions.count, 0)::bigint AS reaction_count,
       COALESCE(reactions.mine, false)::boolean AS reaction_mine
FROM (SELECT DISTINCT unnest(sqlc.arg(event_ids)::uuid[]) AS id) requested
CROSS JOIN LATERAL (
  SELECT id,scope_id,sender_id FROM message WHERE id=requested.id AND owner_actor_id IS NULL OFFSET 0
) root
LEFT JOIN LATERAL (
  SELECT (array_agg(reply.id ORDER BY reply.origin_server_ts DESC))[1] AS latest_id,
         count(*) AS reply_count, bool_or(reply.sender_id = bound_actor()) AS participated
  FROM message reply
  WHERE reply.reply_root_id = root.id AND reply.scope_id = root.scope_id AND reply.owner_actor_id IS NULL
    AND NOT message_redacted(reply.id)
    AND reply.payload IS DISTINCT FROM jsonb_build_object('refs', reply.payload->'refs')
) threads ON true
LEFT JOIN LATERAL (
  SELECT reaction.payload->>'key' AS key, count(*) AS count,
         bool_or(reaction.sender_id = bound_actor()) AS mine
  FROM message reaction
  WHERE reaction.relation_id = root.id AND reaction.scope_id = root.scope_id
    AND reaction.relation_kind = 'reaction' AND reaction.owner_actor_id IS NULL
    AND NOT message_redacted(reaction.id) AND reaction.payload ? 'key'
  GROUP BY reaction.payload->>'key'
) reactions ON true
WHERE threads.reply_count > 0 OR reactions.count IS NOT NULL
ORDER BY root.id, reactions.key;
