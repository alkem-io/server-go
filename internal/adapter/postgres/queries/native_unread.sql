-- name: NativeSyncUnread :many
-- The reader's unread events, each with its room, its lane and the row as stored, which Core decodes and judges under
-- the reader's push rules (#375). A room-wide receipt advances every lane; a main or root receipt advances only its own.
-- The reader's receipts come first. No row at or before the room-wide receipt can be unread, so each room reads only
-- its rows after it. The caller supplies rooms admitted in this snapshot, without the reader's muted rooms. Thread
-- replies count in every room total. Fully-read markers do not change notifications.
-- A receipt is read by its key, the reader's own public or private receipt for a category, never by walking the room's
-- receipts: the room-wide keys for every room, a lane's keys only for a lane with rows after the room-wide receipt.
-- Each key holds its target's time.
WITH RECURSIVE whole AS MATERIALIZED (
  -- Each requested room once, with the reader's room-wide receipt.
  SELECT requested.id,COALESCE(receipt.ts,0) AS ts
  FROM (SELECT DISTINCT unnest(sqlc.arg(rooms)::uuid[]) AS id) requested
  CROSS JOIN LATERAL (
    SELECT max(mark.target_ts) AS ts FROM read_marker mark
    WHERE mark.room_id=requested.id AND mark.reader_id=sqlc.arg(recipient)::uuid
      AND mark.kind IN ('receipt','private_receipt') AND mark.category='unthreaded'
  ) receipt
), recent AS MATERIALIZED (
  -- Each requested room's rows after the reader's room-wide receipt that may notify: a call signal, a text, media or
  -- edit that still has content, a membership change or a reaction.
  SELECT m.id,m.scope_id,m.sender_id,m.relation_id,m.relation_kind,m.reply_root_id,m.payload,m.origin_server_ts,
    kind.name,whole.ts AS whole
  FROM whole
  CROSS JOIN LATERAL (
    SELECT id,scope_id,kind_id,sender_id,owner_actor_id,relation_id,relation_kind,reply_root_id,payload,origin_server_ts
    FROM message WHERE scope_id=whole.id AND origin_server_ts>whole.ts OFFSET 0
  ) m
  CROSS JOIN LATERAL (
    SELECT name FROM attribute_type WHERE id=m.kind_id AND namespace='native' OFFSET 0
  ) kind
  WHERE m.owner_actor_id IS NULL AND m.sender_id IS DISTINCT FROM sqlc.arg(recipient)::uuid
    AND NOT message_redacted(m.id)
    AND (kind.name='call_notify' AND m.payload->>'type'=ANY(sqlc.arg(call_types)::text[])
      OR kind.name IN ('text','media','replace') AND m.payload IS DISTINCT FROM jsonb_build_object('refs',m.payload->'refs')
      OR kind.name IN ('member','reaction'))
), placement_walk AS (
 -- Where each event of recent sits (the Matrix spec's threaded read receipts), the one rule the unread counts and the
 -- receipts share: its own thread edge (reply_root_id), else the thread of the event its edit or reaction relates to.
 -- Those parents are followed by key, at most three hops as the spec recommends, to the first thread edge met. A
 -- reply link is not followed, so a plain reply and a thread root's own edits and reactions are in the main lane. A
 -- relation's parent is in its room (FK).
 SELECT c.id AS event, c.id AS node, c.reply_root_id AS root, c.relation_id, c.relation_kind, 0 AS depth
 FROM recent c
 UNION ALL
 SELECT w.event, m.id, m.reply_root_id, m.relation_id, m.relation_kind, w.depth + 1
 FROM placement_walk w JOIN message m ON m.id = w.relation_id
 WHERE w.root IS NULL AND w.relation_kind IN ('replace','reaction') AND w.depth < 3
), placement AS MATERIALIZED (
 -- The walk's last node decides: its thread edge is the event's lane, none is the main lane (the zero id). A last node
 -- that is no edit or reaction is the terminal the walk reached: a thread's receipt may name an event whose terminal is
 -- the thread's root. Three hops without either leave the event in the main lane with no terminal.
 SELECT DISTINCT ON (w.event) w.event, COALESCE(w.root,'00000000-0000-0000-0000-000000000000'::uuid) AS lane,
  CASE WHEN w.root IS NULL AND w.relation_kind IS DISTINCT FROM 'replace' AND w.relation_kind IS DISTINCT FROM 'reaction'
   THEN w.node END AS terminal
 FROM placement_walk w
 ORDER BY w.event, w.depth DESC

), lane_receipts AS MATERIALIZED (
  -- The reader's receipt of each main or thread lane that has a row after the room-wide receipt.
  SELECT lanes.scope_id,lanes.lane,receipt.ts
  FROM (SELECT DISTINCT r.scope_id,p.lane FROM recent r JOIN placement p ON p.event=r.id) lanes
  CROSS JOIN LATERAL (
    SELECT max(mark.target_ts) AS ts FROM read_marker mark
    WHERE mark.room_id=lanes.scope_id AND mark.reader_id=sqlc.arg(recipient)::uuid
      AND mark.kind IN ('receipt','private_receipt')
      AND mark.category=CASE WHEN lanes.lane='00000000-0000-0000-0000-000000000000'::uuid THEN 'main'
                             ELSE 'root:'||lanes.lane::text END
  ) receipt
)
SELECT r.scope_id AS room_id,p.lane::uuid AS thread_root,r.name::text AS kind,
  -- the message an edit changes, else the event itself: what a mention of it names
  COALESCE(CASE WHEN r.relation_kind='replace' THEN r.relation_id END,r.id)::uuid AS message_id,
  COALESCE(r.sender_id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS sender_id,r.payload
FROM recent r JOIN placement p ON p.event=r.id
LEFT JOIN lane_receipts l ON l.scope_id=r.scope_id AND l.lane=p.lane
WHERE r.origin_server_ts>greatest(r.whole,l.ts,0);

-- name: PushRuleReaders :many
-- Each requested (reader, room) pair's push rule state, read by key: the reader's tags of the room (its mute and room
-- rule), their account push rules and display name, the room's kind and, for a direct or group room, whether the reader
-- has one other joined member there (room_member_count == 2). Any other room's members are its space's, which are not
-- counted.
WITH conversations AS MATERIALIZED (
  SELECT r.id,r.kind FROM room r WHERE r.id=ANY(sqlc.arg(rooms)::uuid[])
), members AS MATERIALIZED (
  SELECT c.resource_id,array_agg(DISTINCT c.actor_id) AS joined FROM credential c
  WHERE c.resource_id=ANY(ARRAY(SELECT id FROM conversations WHERE kind IN ('direct','group')))
    AND c.role::text IN ('member','admin') AND (c.expires_at IS NULL OR c.expires_at > now()) AND public.actor_active(c.actor_id)
  GROUP BY c.resource_id
), faces AS MATERIALIZED (
  SELECT p.entity_id,p.display_name FROM profile p WHERE p.entity_id=ANY(sqlc.arg(actors)::uuid[])
)
SELECT pair.actor_id::uuid AS actor_id, pair.room_id::uuid AS room_id, r.kind::text AS room_kind,
  tags.value AS tags, rules.value AS rules, COALESCE(face.display_name,'')::text AS display_name,
  -- one other joined member, as the sync counts a room's others
  COALESCE(cardinality(m.joined)-(pair.actor_id=ANY(m.joined))::int=1,false)::boolean AS one_to_one
FROM ROWS FROM (unnest(sqlc.arg(actors)::uuid[]), unnest(sqlc.arg(rooms)::uuid[])) pair(actor_id, room_id)
JOIN conversations r ON r.id=pair.room_id
CROSS JOIN LATERAL (
  SELECT (SELECT id FROM attribute_type WHERE namespace='native' AND kind='actor_state' AND name='room_tags') AS tags_kind,
         (SELECT id FROM attribute_type WHERE namespace='native' AND kind='actor_state' AND name='push_rules') AS rules_kind
) k
LEFT JOIN entity_actor_attribute tags ON tags.entity_id=pair.actor_id AND tags.actor_id=pair.actor_id
  AND tags.attribute_type_id=k.tags_kind AND tags.state_key=pair.room_id::text
LEFT JOIN entity_actor_attribute rules ON rules.entity_id=pair.actor_id AND rules.actor_id=pair.actor_id
  AND rules.attribute_type_id=k.rules_kind AND rules.state_key=''
LEFT JOIN faces face ON face.entity_id=pair.actor_id
LEFT JOIN members m ON m.resource_id=pair.room_id;
