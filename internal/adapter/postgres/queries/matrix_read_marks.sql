-- name: MatrixReadMarkerKinds :many
SELECT id, name, options
FROM attribute_type
WHERE namespace = 'native' AND kind = 'message' AND options->>'retry' = 'monotone';

-- name: WriteMatrixReadMarker :one
-- A marker key (room, reader, kind, category) has one row, which only moves forward. A write on a newer target updates
-- it in place and sets tx again, so a sync position sees the move (S21); a write on the same or an older target leaves
-- it. A concurrent write on the same key waits for the first, then moves the row only to a newer target. A written
-- marker wakes its room's syncs, or its reader's for a private marker, as a new message row wakes them.
WITH RECURSIVE readable AS MATERIALIZED (
 SELECT r.id
 FROM room r CROSS JOIN LATERAL public.authz_evaluate(
  ARRAY[ROW(r.id,'READ'::public.authz_privilege)::public.authz_demand],false) verdict
 WHERE r.id = sqlc.arg(room)::uuid AND verdict.allowed
), event AS MATERIALIZED (
 SELECT m.id, m.origin_server_ts, m.reply_root_id, m.relation_id, m.relation_kind
 FROM readable r JOIN message m ON m.scope_id = r.id
 JOIN attribute_type t ON t.id = m.kind_id
 WHERE m.id = sqlc.arg(event)::uuid AND m.owner_actor_id IS NULL
  AND t.namespace = 'native' AND t.options->>'channel' = 'timeline'
), chain AS (
 -- The event's thread by NativeSyncUnread's parent rule: an edit or a reaction follows its parents, at most three, to the
 -- first thread root met. A receipt for a thread may also name its root or the root's own edits and reactions, where
 -- the walk ends, though those count in the main timeline.
 SELECT e.id AS reached, CASE WHEN e.relation_kind IN ('replace','reaction') THEN e.relation_id END AS target,
        e.reply_root_id AS root, 0 AS hops
 FROM event e
 UNION ALL
 SELECT m.id, CASE WHEN m.relation_kind IN ('replace','reaction') THEN m.relation_id END, m.reply_root_id, c.hops + 1
 FROM chain c JOIN message m ON m.id = c.target -- in the event's room: a relation's target shares its scope (FK)
 WHERE c.root IS NULL AND c.hops < 3
), target AS MATERIALIZED (
 SELECT e.id, e.origin_server_ts
 FROM event e
 CROSS JOIN LATERAL (
  SELECT bool_or(c.root IS NOT NULL) AS threaded,
         bool_or(c.root = sqlc.narg(root)::uuid OR c.reached = sqlc.narg(root)::uuid AND c.target IS NULL) AS in_root
  FROM chain c
 ) thread
 WHERE CASE
   WHEN sqlc.arg(category)::text = 'unthreaded' THEN true
   WHEN sqlc.arg(category)::text = 'main' THEN NOT thread.threaded
   ELSE thread.in_root
    AND EXISTS (
     SELECT FROM message root JOIN attribute_type rt ON rt.id = root.kind_id
     WHERE root.id = sqlc.narg(root)::uuid AND root.scope_id = sqlc.arg(room)::uuid
      AND root.owner_actor_id IS NULL AND root.reply_root_id IS NULL
      AND COALESCE(root.relation_kind,'reply') = 'reply'
      AND rt.namespace = 'native' AND rt.name IN ('text','media')
    )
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
       ((SELECT count(*) FROM wake) > 0)::boolean AS written;

-- name: ReadMatrixRoomMarkers :many
-- Each readable room's current markers: every reader's public receipts and the reader's own private receipts and
-- fully_read marker, one row per key, through the room's key prefix. The fence keeps the read one probe per room. A
-- fully_read-only read looks up the reader's one key, so a generic plan reads no other row of the room.
WITH selected AS MATERIALIZED (
 SELECT id FROM room WHERE id = ANY(sqlc.arg(rooms)::uuid[])
), readable AS MATERIALIZED (
 SELECT id AS room_id FROM selected WHERE sqlc.arg(read_checked)::boolean
 UNION ALL
 SELECT verdict.target FROM (
  SELECT ARRAY(SELECT ROW(id,'READ'::public.authz_privilege)::public.authz_demand FROM selected) AS requests
  WHERE NOT sqlc.arg(read_checked)::boolean
 ) demands
 CROSS JOIN LATERAL public.authz_evaluate(demands.requests,false) verdict(target,privilege,allowed,proofs)
 WHERE verdict.allowed
)
SELECT mark.room_id, mark.kind, mark.reader_id, mark.category, mark.target_id, mark.read_at
FROM readable r
CROSS JOIN LATERAL (
 SELECT mark.room_id, mark.kind, mark.reader_id, mark.category, mark.target_id, mark.read_at
 FROM read_marker mark
 WHERE NOT sqlc.arg(fully_read_only)::boolean AND mark.room_id = r.room_id
  AND (mark.reader_id = bound_actor() OR mark.kind = 'receipt')
 UNION ALL
 SELECT own.room_id, own.kind, own.reader_id, own.category, own.target_id, own.read_at
 FROM read_marker own
 WHERE sqlc.arg(fully_read_only)::boolean AND own.room_id = r.room_id AND own.reader_id = bound_actor()
  AND own.kind = 'fully_read' AND own.category = 'unthreaded'
 OFFSET 0
) mark
ORDER BY mark.room_id, mark.kind, mark.reader_id, mark.category;

-- name: ReadMatrixRoomMarkersSince :many
-- Each readable room's markers moved after the position: a move sets the row's tx again, so the rows the position does
-- not show are exactly the moved markers, read through the room's (room, tx) index. The caller reads a room fresh to
-- the client in full.
WITH selected AS MATERIALIZED (
 SELECT id FROM room WHERE id = ANY(sqlc.arg(rooms)::uuid[])
), readable AS MATERIALIZED (
 SELECT id AS room_id FROM selected WHERE sqlc.arg(read_checked)::boolean
 UNION ALL
 SELECT verdict.target FROM (
  SELECT ARRAY(SELECT ROW(id,'READ'::public.authz_privilege)::public.authz_demand FROM selected) AS requests
  WHERE NOT sqlc.arg(read_checked)::boolean
 ) demands
 CROSS JOIN LATERAL public.authz_evaluate(demands.requests,false) verdict(target,privilege,allowed,proofs)
 WHERE verdict.allowed
)
SELECT mark.room_id, mark.kind, mark.reader_id, mark.category, mark.target_id, mark.read_at
FROM readable r
CROSS JOIN LATERAL (
 SELECT mark.room_id, mark.kind, mark.reader_id, mark.category, mark.target_id, mark.read_at
 FROM read_marker mark
 WHERE mark.room_id = r.room_id AND mark.tx >= pg_snapshot_xmin(sqlc.arg(since_snapshot)::text::pg_snapshot)
  AND NOT pg_visible_in_snapshot(mark.tx, sqlc.arg(since_snapshot)::text::pg_snapshot)
  AND (mark.reader_id = bound_actor() AND (mark.kind = 'fully_read' OR NOT sqlc.arg(fully_read_only)::boolean)
       OR mark.kind = 'receipt' AND NOT sqlc.arg(fully_read_only)::boolean)
 OFFSET 0
) mark
ORDER BY mark.room_id, mark.kind, mark.reader_id, mark.category;
