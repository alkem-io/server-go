-- Matrix read markers and receipts move from message to their own table, one row per room, reader, kind and category,
-- moved forward in place (issue #404). A sync position sees a move through read_marker.tx, set again on every move
-- (S21-SYNC-SNAPSHOT-TOKEN). No trigger: the writer sends its own wake.
CREATE TABLE public.read_marker (
  room_id uuid NOT NULL REFERENCES public.entity(id) ON DELETE CASCADE,
  reader_id uuid NOT NULL,
  kind text NOT NULL CHECK(kind IN ('receipt','private_receipt','fully_read')),
  category text NOT NULL,
  target_id uuid NOT NULL,
  target_ts bigint NOT NULL,
  read_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  tx xid8 NOT NULL DEFAULT pg_current_xact_id(),
  PRIMARY KEY(room_id,reader_id,kind,category)
);
CREATE INDEX idx_read_marker_room_tx ON public.read_marker(room_id,tx);

-- Each key keeps the row the reads before this migration returned as its current marker: the newest target, then
-- the newest row. A public receipt's reader is its sender, a private one's its owner. A receipt stored before receipts
-- carried a thread has no category and is unthreaded, as Matrix reads a receipt without a thread id; it shares its key
-- with the reader's other unthreaded receipts, so rows are grouped by the table's own key. A row keeps its time and
-- its writing transaction, so a sync position that already showed it does not send it again.
INSERT INTO public.read_marker(room_id,reader_id,kind,category,target_id,target_ts,read_at,tx)
SELECT DISTINCT ON (mark.scope_id,t.name,k.reader_id,k.category)
       mark.scope_id, k.reader_id, t.name, k.category, mark.relation_id, target.origin_server_ts, mark.created_at, mark.tx
FROM public.message mark
JOIN public.attribute_type t ON t.id=mark.kind_id
JOIN public.message target ON target.scope_id=mark.scope_id AND target.id=mark.relation_id
CROSS JOIN LATERAL (VALUES (COALESCE(mark.owner_actor_id,mark.sender_id),
  CASE WHEN t.name='fully_read' THEN 'unthreaded' ELSE COALESCE(mark.payload->>'category','unthreaded') END)) k(reader_id,category)
WHERE mark.relation_kind IN ('receipt','fully_read') AND k.reader_id IS NOT NULL
ORDER BY mark.scope_id,t.name,k.reader_id,k.category,target.origin_server_ts DESC,mark.origin_server_ts DESC;

DELETE FROM public.message WHERE relation_kind IN ('receipt','fully_read');

-- The read markers were the only private message rows; their index has nothing left to serve.
DROP INDEX public.idx_message_private_state;
