-- name: NativeSyncConversationSnapshot :one
SELECT (pg_control_system()).system_identifier::bigint AS system_identifier,
       (pg_control_checkpoint()).timeline_id::bigint AS timeline_id,
       pg_current_snapshot()::text AS snapshot;

-- name: NativeSyncConversationRooms :many
-- The supplied joined IDs come from the native projection in this snapshot.
WITH joined AS MATERIALIZED (
  SELECT e.id,e.created_at,r.kind,r.pair_key,
    COALESCE(parent.entity_type='messaging' AND r.kind IN ('direct','group'),false)::boolean AS is_conversation
  FROM unnest(sqlc.arg(joined_ids)::uuid[]) ids(id)
  CROSS JOIN LATERAL (SELECT id,parent_id,created_at FROM entity WHERE id=ids.id OFFSET 0) e
  CROSS JOIN LATERAL (SELECT entity_type FROM entity WHERE id=e.parent_id OFFSET 0) parent
  LEFT JOIN room r ON r.id=e.id
), heroes AS MATERIALIZED (
  SELECT r.id AS room_id, roster.actor_id, roster.others, roster.joined_at
  FROM joined r
  CROSS JOIN LATERAL (
    SELECT member.actor_id, count(*) OVER () AS others, member.joined_at
    FROM (
      SELECT c.actor_id, min(c.created_at) AS joined_at
      FROM credential c
      WHERE c.resource_id = r.id AND c.actor_id <> bound_actor()
        AND c.role::text IN ('member', 'admin')
        AND (c.expires_at IS NULL OR c.expires_at > now())
        AND public.actor_active(c.actor_id)
      GROUP BY c.actor_id
    ) member
    ORDER BY member.joined_at, member.actor_id
    LIMIT 5
  ) roster
  WHERE r.is_conversation
), profile_targets AS (
  SELECT h.actor_id FROM heroes h UNION SELECT bound_actor()
), numbered AS (
  SELECT actor_id,(row_number() OVER (ORDER BY actor_id)-1)/100 AS batch FROM profile_targets
), readable_profiles AS MATERIALIZED (
  SELECT verdict.target FROM (
    SELECT array_agg(ROW(actor_id,'READ_META')::public.authz_demand) AS demands FROM numbered GROUP BY batch
  ) b CROSS JOIN LATERAL public.authz_evaluate(b.demands,false) verdict(target,privilege,allowed,proofs)
  WHERE verdict.allowed
)
SELECT r.id, r.is_conversation::boolean AS is_conversation,
       COALESCE(viewer.display_name, '')::text AS viewer_name,
       COALESCE(CASE WHEN r.is_conversation AND r.kind = 'direct' THEN r.pair_key END, '')::text AS pair_key,
       COALESCE(h.actor_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS hero_actor,
       COALESCE(hero.display_name, '')::text AS hero_name,
       COALESCE(h.others, 0)::bigint AS others,
       COALESCE(latest.origin_server_ts, floor(extract(epoch FROM r.created_at)*1000)::bigint)::bigint AS activity
FROM joined r
LEFT JOIN readable_profiles own ON own.target = bound_actor()
LEFT JOIN profile viewer ON viewer.entity_id = own.target
LEFT JOIN LATERAL (
  SELECT m.origin_server_ts
  FROM message m JOIN attribute_type t ON t.id=m.kind_id
  WHERE sqlc.arg(sliding)::boolean AND m.scope_id=r.id AND m.owner_actor_id IS NULL
    AND t.namespace='native' AND t.options->>'channel'='timeline'
  ORDER BY m.origin_server_ts DESC
  LIMIT 1
) latest ON r.kind IS NOT NULL
LEFT JOIN heroes h ON h.room_id = r.id
LEFT JOIN readable_profiles allowed ON allowed.target = h.actor_id
LEFT JOIN profile hero ON hero.entity_id = allowed.target
ORDER BY r.id, h.joined_at, h.actor_id;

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

-- name: NativeSyncRoomsBelow :many
-- The rooms below one of the spaces: only those can be a space's collapsed child. Each room walks up to the first of the
-- spaces or to the platform (the one entity that is its own parent).
WITH RECURSIVE up(room,id,parent_id) AS (
  SELECT e.id,e.id,e.parent_id FROM unnest(sqlc.arg(rooms)::uuid[]) r(id)
  CROSS JOIN LATERAL (SELECT id,parent_id FROM entity WHERE id=r.id OFFSET 0) e
  UNION ALL
  SELECT u.room,e.id,e.parent_id FROM up u
  CROSS JOIN LATERAL (SELECT id,parent_id FROM entity WHERE id=u.parent_id OFFSET 0) e
  WHERE u.parent_id<>u.id AND NOT u.id=ANY(sqlc.arg(spaces)::uuid[])
)
SELECT u.room::uuid AS room FROM up u WHERE u.id=ANY(sqlc.arg(spaces)::uuid[]);

-- name: NativeSyncConversationScope :many
-- The reader's direct and group rooms, from the live credentials the projection's conversation scope starts from, each
-- with a direct room's pair key and whether a change mark (MarkRoomChanges) is after the client's snapshot.
SELECT DISTINCT r.id::uuid AS room_id, COALESCE(CASE WHEN r.kind = 'direct' THEN r.pair_key END, '')::text AS pair_key,
       COALESCE(NOT pg_visible_in_snapshot(r.change_tx, sqlc.arg(previous_snapshot)::text::pg_snapshot), false)::boolean AS marked
FROM credential c
CROSS JOIN LATERAL (
  SELECT r.id, r.kind, r.pair_key, r.change_tx FROM room r WHERE r.id = c.resource_id AND r.kind IN ('direct', 'group') OFFSET 0
) r
WHERE c.actor_id = bound_actor() AND c.resource_type = 'room' AND c.role::text IN ('member', 'admin')
  AND (c.expires_at IS NULL OR c.expires_at > now());

-- name: MarkRoomChanges :exec
-- A write that changes what a sync shows of a direct or group room without a message row marks the room in its own
-- transaction: each named entity that is such a room, and each such room where a named actor holds a role. A classic
-- sync reads again only the rooms with a row or a mark its position does not show (#325). The mark wakes no sync.
UPDATE room r SET change_tx = pg_current_xact_id()
FROM (
  SELECT unnest(sqlc.arg(entities)::uuid[]) AS id
  UNION
  SELECT c.resource_id FROM credential c
  WHERE c.actor_id = ANY(sqlc.arg(entities)::uuid[]) AND c.resource_type = 'room' AND c.role::text IN ('member', 'admin')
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
    OR ((sqlc.arg(global_tags)::boolean OR cardinality(sqlc.narg(tag_rooms)::uuid[])>0) AND t.name IN ('room_tags','marked_unread')))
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
-- Roots by their newest valid reply, newest first. The room's thread replies are walked newest first from the position
-- in their own index; a valid reply is kept only when its root has no newer valid reply, so each root comes once, at its
-- newest reply, and the walk stops at the page. Each probe reads its root's index in time order and stops at the first
-- row; it takes the room as a filter (IS NOT DISTINCT FROM), never as a key of the room's every message.
SELECT root.id, reply.origin_server_ts AS latest_ts
FROM message reply
JOIN message root ON root.id = reply.reply_root_id AND root.scope_id = reply.scope_id
CROSS JOIN LATERAL (
  SELECT count(*) = 0 AS newest FROM (
    SELECT FROM message newer
    WHERE newer.reply_root_id = reply.reply_root_id AND newer.origin_server_ts > reply.origin_server_ts
      AND newer.scope_id IS NOT DISTINCT FROM reply.scope_id AND newer.owner_actor_id IS NULL
      AND NOT message_redacted(newer.id)
      AND newer.payload IS DISTINCT FROM jsonb_build_object('refs', newer.payload->'refs')
    ORDER BY newer.origin_server_ts
    LIMIT 1
  ) superseding
) probe
WHERE reply.scope_id = sqlc.arg(room_id)::uuid AND reply.reply_root_id IS NOT NULL
  AND reply.origin_server_ts < COALESCE(sqlc.narg(before_ts)::bigint, 9007199254740992)
  AND reply.owner_actor_id IS NULL AND NOT message_redacted(reply.id)
  AND reply.payload IS DISTINCT FROM jsonb_build_object('refs', reply.payload->'refs')
  AND probe.newest
ORDER BY reply.origin_server_ts DESC
LIMIT sqlc.arg(page_size)::bigint;

-- name: NativeSyncParticipatedThreadRoots :many
-- The roots the reader wrote or answered, by their newest valid reply, newest first. The candidates are the reader's own
-- messages in the room (idx_message_room_sender): a root they wrote, or a valid reply of theirs naming its root. A
-- candidate costs a keyed root read and one probe for the root's newest valid reply, so the read grows with the reader's
-- messages in the room, never with the room's other threads. The probe seeks the root's replies from the newest one
-- and reads none older than the reader's own newest valid reply there (the floor; 0 for a root of theirs). It names no
-- room (a thread reply's room is its root's, as every writer checks): a room condition would make the planner take the
-- root's replies for a few and read them all.
SELECT root.id, latest.origin_server_ts AS latest_ts
FROM (
  SELECT COALESCE(m.reply_root_id, m.id) AS id,
    COALESCE(max(m.origin_server_ts) FILTER (WHERE m.reply_root_id IS NOT NULL), 0) AS floor
  FROM message m
  WHERE m.scope_id = sqlc.arg(room_id)::uuid AND m.sender_id = bound_actor()
    AND m.state_key IS NULL AND (m.relation_kind IS NULL OR m.relation_kind = 'reply')
    AND (m.reply_root_id IS NULL OR m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
      AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs'))
  GROUP BY 1
) candidate
CROSS JOIN LATERAL (
  SELECT root.id FROM message root WHERE root.id = candidate.id AND root.scope_id = sqlc.arg(room_id)::uuid OFFSET 0
) root
CROSS JOIN LATERAL (
  SELECT newest.origin_server_ts FROM message newest
  WHERE newest.reply_root_id = root.id AND newest.origin_server_ts >= candidate.floor
    AND newest.owner_actor_id IS NULL AND NOT message_redacted(newest.id)
    AND newest.payload IS DISTINCT FROM jsonb_build_object('refs', newest.payload->'refs')
  ORDER BY newest.origin_server_ts DESC
  LIMIT 1
) latest
WHERE latest.origin_server_ts < COALESCE(sqlc.narg(before_ts)::bigint, 9007199254740992)
ORDER BY latest.origin_server_ts DESC
LIMIT sqlc.arg(page_size)::bigint;

-- name: NativeSyncConversationEventPosition :one
-- The event's position and whether it roots its relation chain: neither a thread reply nor a reaction or edit.
SELECT m.origin_server_ts,
  (m.reply_root_id IS NULL AND m.relation_kind IS DISTINCT FROM 'reaction' AND m.relation_kind IS DISTINCT FROM 'replace')::boolean AS chain_root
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
-- An event's direct relations of the requested kinds, one page in either direction: each kind is one seek of its own
-- index from the position (thread replies by root, annotations and edits by relation and kind), stopped at the page
-- size, and the kinds are merged by time. The seeks name no room: the event was read in the room, and its relations lie
-- in its room (the relation's composite key; a thread reply's room is its root's, as every writer checks), while a room
-- condition would make the planner take the event's relations for a few and read them all; the page's events are then
-- read back from this room alone.
SELECT child.id, child.origin_server_ts
FROM unnest(sqlc.arg(kinds)::text[]) AS requested(kind)
CROSS JOIN LATERAL (
  (SELECT m.id, m.origin_server_ts FROM message m
   WHERE requested.kind = 'thread' AND NOT sqlc.arg(forward)::boolean AND m.reply_root_id = sqlc.arg(event_id)::uuid
     AND m.origin_server_ts < COALESCE(sqlc.narg(from_ts)::bigint, 9007199254740992)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
   ORDER BY m.origin_server_ts DESC LIMIT sqlc.arg(page_size)::bigint)
  UNION ALL
  (SELECT m.id, m.origin_server_ts FROM message m
   WHERE requested.kind = 'thread' AND sqlc.arg(forward)::boolean AND m.reply_root_id = sqlc.arg(event_id)::uuid
     AND m.origin_server_ts > COALESCE(sqlc.narg(from_ts)::bigint, 0)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
   ORDER BY m.origin_server_ts LIMIT sqlc.arg(page_size)::bigint)
  UNION ALL
  (SELECT m.id, m.origin_server_ts FROM message m
   WHERE requested.kind <> 'thread' AND NOT sqlc.arg(forward)::boolean
     AND m.relation_id = sqlc.arg(event_id)::uuid AND m.relation_kind = requested.kind
     AND m.origin_server_ts < COALESCE(sqlc.narg(from_ts)::bigint, 9007199254740992)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
   ORDER BY m.origin_server_ts DESC LIMIT sqlc.arg(page_size)::bigint)
  UNION ALL
  (SELECT m.id, m.origin_server_ts FROM message m
   WHERE requested.kind <> 'thread' AND sqlc.arg(forward)::boolean
     AND m.relation_id = sqlc.arg(event_id)::uuid AND m.relation_kind = requested.kind
     AND m.origin_server_ts > COALESCE(sqlc.narg(from_ts)::bigint, 0)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
   ORDER BY m.origin_server_ts LIMIT sqlc.arg(page_size)::bigint)
) child
ORDER BY CASE WHEN sqlc.arg(forward)::boolean THEN child.origin_server_ts END,
         CASE WHEN NOT sqlc.arg(forward)::boolean THEN child.origin_server_ts END DESC
LIMIT sqlc.arg(page_size)::bigint;

-- name: NativeSyncEventRelationChain :many
-- The recursive relations of a chain root (MaxRelationDepth levels), one page in either direction, as
-- NativeSyncEventRelations reads the first level: thread replies by root, which have no thread of their own, and
-- reactions and edits at every level by their chain root and kind. A reaction or edit below the first level counts when
-- its target, and that target's target below the second level, is a reply or a reaction or edit whose own target is the
-- root: two keyed reads at most (up and top), for the depth of three levels, where the levels above are never read
-- whole. A redacted or erased message's rows below it are deleted with it, so the levels above only skip a stub (its
-- payload down to its refs) for what arrived after: a reaction committed beside its target's redaction, or one on an
-- erased message, which the reaction's admission does not refuse.
SELECT child.id, child.origin_server_ts
FROM unnest(sqlc.arg(kinds)::text[]) AS requested(kind)
CROSS JOIN LATERAL (
  (SELECT m.id, m.origin_server_ts FROM message m
   WHERE requested.kind = 'thread' AND NOT sqlc.arg(forward)::boolean AND m.reply_root_id = sqlc.arg(event_id)::uuid
     AND m.origin_server_ts < COALESCE(sqlc.narg(from_ts)::bigint, 9007199254740992)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
   ORDER BY m.origin_server_ts DESC LIMIT sqlc.arg(page_size)::bigint)
  UNION ALL
  (SELECT m.id, m.origin_server_ts FROM message m
   WHERE requested.kind = 'thread' AND sqlc.arg(forward)::boolean AND m.reply_root_id = sqlc.arg(event_id)::uuid
     AND m.origin_server_ts > COALESCE(sqlc.narg(from_ts)::bigint, 0)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
   ORDER BY m.origin_server_ts LIMIT sqlc.arg(page_size)::bigint)
  UNION ALL
  (SELECT m.id, m.origin_server_ts FROM message m
   LEFT JOIN LATERAL (
     SELECT up.reply_root_id, up.relation_id FROM message up
     WHERE up.id = m.relation_id AND m.relation_id <> sqlc.arg(event_id)::uuid
       AND up.payload IS DISTINCT FROM jsonb_build_object('refs', up.payload->'refs') OFFSET 0
   ) up ON true
   LEFT JOIN LATERAL (
     SELECT top.reply_root_id, top.relation_id FROM message top
     WHERE top.id = up.relation_id AND up.reply_root_id IS NULL AND up.relation_id <> sqlc.arg(event_id)::uuid
       AND top.payload IS DISTINCT FROM jsonb_build_object('refs', top.payload->'refs') OFFSET 0
   ) top ON true
   WHERE requested.kind <> 'thread' AND NOT sqlc.arg(forward)::boolean
     AND m.relation_root_id = sqlc.arg(event_id)::uuid AND m.relation_kind = requested.kind
     AND m.origin_server_ts < COALESCE(sqlc.narg(from_ts)::bigint, 9007199254740992)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
     AND (m.relation_id = sqlc.arg(event_id)::uuid OR up.reply_root_id = sqlc.arg(event_id)::uuid
       OR up.relation_id = sqlc.arg(event_id)::uuid OR top.reply_root_id = sqlc.arg(event_id)::uuid
       OR top.relation_id = sqlc.arg(event_id)::uuid)
   ORDER BY m.origin_server_ts DESC LIMIT sqlc.arg(page_size)::bigint)
  UNION ALL
  (SELECT m.id, m.origin_server_ts FROM message m
   LEFT JOIN LATERAL (
     SELECT up.reply_root_id, up.relation_id FROM message up
     WHERE up.id = m.relation_id AND m.relation_id <> sqlc.arg(event_id)::uuid
       AND up.payload IS DISTINCT FROM jsonb_build_object('refs', up.payload->'refs') OFFSET 0
   ) up ON true
   LEFT JOIN LATERAL (
     SELECT top.reply_root_id, top.relation_id FROM message top
     WHERE top.id = up.relation_id AND up.reply_root_id IS NULL AND up.relation_id <> sqlc.arg(event_id)::uuid
       AND top.payload IS DISTINCT FROM jsonb_build_object('refs', top.payload->'refs') OFFSET 0
   ) top ON true
   WHERE requested.kind <> 'thread' AND sqlc.arg(forward)::boolean
     AND m.relation_root_id = sqlc.arg(event_id)::uuid AND m.relation_kind = requested.kind
     AND m.origin_server_ts > COALESCE(sqlc.narg(from_ts)::bigint, 0)
     AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
     AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
     AND (m.relation_id = sqlc.arg(event_id)::uuid OR up.reply_root_id = sqlc.arg(event_id)::uuid
       OR up.relation_id = sqlc.arg(event_id)::uuid OR top.reply_root_id = sqlc.arg(event_id)::uuid
       OR top.relation_id = sqlc.arg(event_id)::uuid)
   ORDER BY m.origin_server_ts LIMIT sqlc.arg(page_size)::bigint)
) child
ORDER BY CASE WHEN sqlc.arg(forward)::boolean THEN child.origin_server_ts END,
         CASE WHEN NOT sqlc.arg(forward)::boolean THEN child.origin_server_ts END DESC
LIMIT sqlc.arg(page_size)::bigint;

-- name: NativeSyncEventRelationTree :many
-- The recursive read below an event inside a chain (a thread reply, reaction or edit): it reads the event's own
-- reactions and edits level by level, each level above read whole (at most MaxRelationDepth levels).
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

-- name: NativeSyncUnread :many
-- A room-wide receipt advances every timeline; a main or root receipt advances only its own.
-- The reader's receipts come first. No row at or before the room-wide receipt can be unread, so each room reads only
-- its rows after it. The caller supplies rooms admitted in this snapshot, without the reader's muted rooms. Thread
-- replies count in every room total. Fully-read markers do not change notifications.
-- A receipt is read by its key, the reader's own public or private receipt for a category, never by walking the room's
-- receipts: the room-wide keys for every room, a lane's keys only for a lane with rows after the room-wide receipt.
-- Each key holds its target's time.
WITH whole AS MATERIALIZED (
  -- Each requested room once, with the reader's room-wide receipt.
  SELECT requested.id,COALESCE(receipt.ts,0) AS ts
  FROM (SELECT DISTINCT unnest(sqlc.arg(rooms)::uuid[]) AS id) requested
  CROSS JOIN LATERAL (
    SELECT max(mark.target_ts) AS ts FROM read_marker mark
    WHERE mark.room_id=requested.id AND mark.reader_id=sqlc.arg(recipient)::uuid
      AND mark.kind IN ('receipt','private_receipt') AND mark.category='unthreaded'
  ) receipt
), activity AS (
  -- Each requested room's rows after the reader's room-wide receipt.
  SELECT m.id,m.scope_id,m.reply_root_id,m.payload,m.origin_server_ts,kind.name,
    COALESCE(m.reply_root_id,'00000000-0000-0000-0000-000000000000'::uuid) AS lane,whole.ts AS whole
  FROM whole
  CROSS JOIN LATERAL (
    SELECT id,scope_id,kind_id,sender_id,owner_actor_id,reply_root_id,payload,origin_server_ts
    FROM message WHERE scope_id=whole.id AND origin_server_ts>whole.ts OFFSET 0
  ) m
  CROSS JOIN LATERAL (
    SELECT name FROM attribute_type WHERE id=m.kind_id AND namespace='native' OFFSET 0
  ) kind
  WHERE m.owner_actor_id IS NULL AND m.sender_id IS DISTINCT FROM sqlc.arg(recipient)::uuid
    AND NOT message_redacted(m.id)
    AND (kind.name='call_notify' AND m.payload->>'type'=ANY(sqlc.arg(call_types)::text[])
      OR kind.name IN ('text','media','sticker') AND m.payload IS DISTINCT FROM jsonb_build_object('refs',m.payload->'refs')
        AND m.payload->>'text_type' IS DISTINCT FROM 'notice')
), lane_receipts AS MATERIALIZED (
  -- The reader's receipt of each main or thread lane that has a row after the room-wide receipt.
  SELECT lanes.scope_id,lanes.lane,receipt.ts
  FROM (SELECT DISTINCT scope_id,lane FROM activity) lanes
  CROSS JOIN LATERAL (
    SELECT max(mark.target_ts) AS ts FROM read_marker mark
    WHERE mark.room_id=lanes.scope_id AND mark.reader_id=sqlc.arg(recipient)::uuid
      AND mark.kind IN ('receipt','private_receipt')
      AND mark.category=CASE WHEN lanes.lane='00000000-0000-0000-0000-000000000000'::uuid THEN 'main'
                             ELSE 'root:'||lanes.lane::text END
  ) receipt
), unread AS MATERIALIZED (
  SELECT a.* FROM activity a
  LEFT JOIN (
    SELECT scope_id,lane,max(ts) AS ts FROM lane_receipts GROUP BY scope_id,lane
  ) l ON l.scope_id=a.scope_id AND l.lane=a.lane
  WHERE a.origin_server_ts>greatest(a.whole,l.ts,0)
), mentioned AS (
  SELECT o.payload->>'message_id' AS event_key
  FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
  WHERE sqlc.narg(mention_channel)::text IS NOT NULL
    AND d.recipient_id=sqlc.arg(recipient)::uuid AND d.purpose='mention'
    AND d.channel=sqlc.narg(mention_channel)::text AND d.state IN ('sending','sent','sent_unknown')
)
SELECT scope_id AS room_id,
  COALESCE(CASE WHEN sqlc.arg(by_thread)::boolean AND name<>'call_notify' THEN reply_root_id END,
    '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS thread_root,
  count(*)::bigint AS notifications,
  count(*) FILTER (WHERE name<>'call_notify' AND payload#>'{mentions,actors}' ? sqlc.arg(recipient)::uuid::text)::bigint AS highlights,
  (CASE WHEN name='call_notify' THEN payload->>'type' ELSE '' END)::text AS call_type,
  COALESCE(CASE WHEN name='call_notify' THEN payload#>>'{content,notification_type}' END,'')::text AS notification_type,
  COALESCE(CASE WHEN name='call_notify' THEN payload#>>'{content,notify_type}' END,'')::text AS notify_type
FROM unread
WHERE NOT EXISTS (SELECT FROM mentioned WHERE mentioned.event_key=unread.id::text)
GROUP BY 1,2,5,6,7;
