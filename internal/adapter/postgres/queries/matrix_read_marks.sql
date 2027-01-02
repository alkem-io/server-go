-- name: MatrixReadMarkerKinds :many
SELECT id, name, options
FROM attribute_type
WHERE namespace = 'native' AND kind = 'message' AND options->>'retry' = 'monotone';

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
