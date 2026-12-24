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

-- Each key keeps exactly the row the reads before this migration returned as its current marker: the same rows and
-- the same order as their DISTINCT ON (the newest target, then the newest row). A public receipt's reader is its
-- sender, a private one's its owner. A row keeps its time and its writing transaction, so a sync position that
-- already showed it does not send it again.
INSERT INTO public.read_marker(room_id,reader_id,kind,category,target_id,target_ts,read_at,tx)
SELECT DISTINCT ON (mark.scope_id,mark.kind_id,mark.owner_actor_id,mark.state_key)
       mark.scope_id, COALESCE(mark.owner_actor_id,mark.sender_id), t.name,
       CASE WHEN t.name='fully_read' THEN 'unthreaded' ELSE mark.payload->>'category' END,
       mark.relation_id, target.origin_server_ts, mark.created_at, mark.tx
FROM public.message mark
JOIN public.attribute_type t ON t.id=mark.kind_id
JOIN public.message target ON target.scope_id=mark.scope_id AND target.id=mark.relation_id
WHERE mark.relation_kind IN ('receipt','fully_read') AND (mark.owner_actor_id IS NOT NULL OR mark.sender_id IS NOT NULL)
ORDER BY mark.scope_id,mark.kind_id,mark.owner_actor_id,mark.state_key,target.origin_server_ts DESC,
         mark.origin_server_ts DESC;

DELETE FROM public.message WHERE relation_kind IN ('receipt','fully_read');

-- The read markers were the only private message rows; their index has nothing left to serve.
DROP INDEX public.idx_message_private_state;
