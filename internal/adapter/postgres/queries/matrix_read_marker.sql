-- name: WriteMatrixReadMarker :one
-- A marker key (room, reader, kind, category) has one row, which only moves forward. A write on a newer target updates
-- it in place and sets tx again, so a sync position sees the move (S21); a write on the same or an older target leaves
-- it. A concurrent write on the same key waits for the first, then moves the row only to a newer target. A written
-- marker wakes its room's syncs, or its reader's for a private marker, as a new message row wakes them.
WITH RECURSIVE readable AS MATERIALIZED (
 SELECT r.id, r.kind
 FROM room r CROSS JOIN LATERAL public.authz_evaluate(
  ARRAY[ROW(r.id,'READ'::public.authz_privilege)::public.authz_demand],false) verdict
 WHERE r.id = sqlc.arg(room)::uuid AND verdict.allowed
), event AS MATERIALIZED (
 SELECT m.id, m.origin_server_ts, m.reply_root_id, m.relation_id, m.relation_kind
 FROM readable r JOIN message m ON m.scope_id = r.id
 JOIN attribute_type t ON t.id = m.kind_id
 WHERE m.id = sqlc.arg(event)::uuid AND m.owner_actor_id IS NULL
  AND t.namespace = 'native' AND t.options->>'channel' = 'timeline'
), placement_walk AS (
 -- Where each event of event sits (the Matrix spec's threaded read receipts), the one rule the unread counts and the
 -- receipts share: its own thread edge (reply_root_id), else the thread of the event its edit or reaction relates to.
 -- Those parents are followed by key, at most three hops as the spec recommends, to the first thread edge met. A
 -- reply link is not followed, so a plain reply and a thread root's own edits and reactions are in the main lane. A
 -- relation's parent is in its room (FK).
 SELECT c.id AS event, c.id AS node, c.reply_root_id AS root, c.relation_id, c.relation_kind, 0 AS depth
 FROM event c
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

), target AS MATERIALIZED (
 -- A room-wide receipt may name any timeline event, a main one only an event of the main lane. A thread's receipt names
 -- an event of the thread, or its root or an edit or reaction of the root (which still counts in the main lane), when
 -- the root is a valid root with at least one reply in the room, read through the reply index.
 SELECT e.id, e.origin_server_ts
 FROM event e JOIN placement p ON p.event = e.id
 WHERE CASE
   WHEN sqlc.arg(category)::text = 'unthreaded' THEN true
   WHEN sqlc.arg(category)::text = 'main' THEN p.lane = '00000000-0000-0000-0000-000000000000'::uuid
   ELSE (p.lane = sqlc.narg(root)::uuid OR p.terminal = sqlc.narg(root)::uuid)
    AND EXISTS (
     SELECT FROM message root JOIN attribute_type rt ON rt.id = root.kind_id
     WHERE root.id = sqlc.narg(root)::uuid AND root.scope_id = sqlc.arg(room)::uuid
      AND root.owner_actor_id IS NULL AND root.reply_root_id IS NULL
      AND COALESCE(root.relation_kind,'reply') = 'reply'
      AND rt.namespace = 'native' AND rt.name IN ('text','media')
    )
    AND EXISTS (SELECT FROM message reply WHERE reply.reply_root_id = sqlc.narg(root)::uuid AND reply.scope_id = sqlc.arg(room)::uuid)
  END
), written AS (
 INSERT INTO read_marker AS mark(room_id,reader_id,kind,category,target_id,target_ts)
 SELECT sqlc.arg(room)::uuid, bound_actor(), sqlc.arg(kind)::text, sqlc.arg(category)::text, target.id,
        target.origin_server_ts
 FROM target
 ON CONFLICT (room_id,reader_id,kind,category) DO UPDATE
 SET target_id = excluded.target_id, target_ts = excluded.target_ts, read_at = excluded.read_at,
     tx = pg_current_xact_id()
 WHERE mark.target_ts < excluded.target_ts
 RETURNING CASE WHEN mark.kind = 'receipt' THEN mark.room_id ELSE mark.reader_id END AS woken
), wake AS MATERIALIZED (
 SELECT pg_notify(sqlc.arg(wake_channel)::text, woken::text) FROM written
)
SELECT EXISTS(SELECT FROM readable)::boolean AS allowed, EXISTS(SELECT FROM target)::boolean AS valid,
       ((SELECT count(*) FROM wake) > 0)::boolean AS written,
       EXISTS(SELECT FROM readable WHERE kind IN ('direct','group'))::boolean AS messaging;
