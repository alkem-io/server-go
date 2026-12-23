-- A read marker or receipt key (room, kind, owner, state key) keeps one row, which WriteMatrixReadMarker moves forward in
-- place (issue #404). Every reader wants only a key's current marker, and a sync token sees the move through tx, set
-- again on the update (S21-SYNC-SNAPSHOT-TOKEN, api-second-pass.md §9: "set again on client-visible updates").

-- A marker row may move: its target, time, writing transaction, retry key and creation time change, never its key or
-- its other headers. Only the declaration and the header comparison of the existing trigger function change.
CREATE OR REPLACE FUNCTION public.trg_message_identity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE scrub_ uuid; redaction_ uuid; permitted_ boolean; moved_ text[]:=CASE WHEN OLD.relation_kind IN ('receipt','fully_read') THEN '{relation_id,origin_server_ts,tx,dedupe_key,request_hash,created_at}' ELSE '{}' END;
BEGIN
 IF (to_jsonb(NEW)-ARRAY['payload','media_file_id','media_locator_id']-moved_)
    IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['payload','media_file_id','media_locator_id']-moved_) THEN
  RAISE EXCEPTION 'message headers are immutable' USING ERRCODE='AKX02'; END IF;
 IF NEW.payload IS DISTINCT FROM OLD.payload AND cardinality(moved_)=0 THEN
  scrub_:=nullif(current_setting('app.message_scrub_actor',true),'')::uuid;
  redaction_:=nullif(current_setting('app.message_scrub_redaction',true),'')::uuid;
  permitted_:=NEW.payload=jsonb_build_object('refs',OLD.payload->'refs') AND (
   (scrub_ IS NOT NULL AND OLD.sender_id=scrub_ AND EXISTS(SELECT 1 FROM attribute_type
     WHERE id=OLD.kind_id AND options->>'channel'='timeline'))
   OR EXISTS(SELECT 1 FROM message r CROSS JOIN LATERAL message_redaction_targets(r.relation_id) target
     WHERE r.id=redaction_ AND r.relation_kind='redaction' AND r.tx=pg_current_xact_id_if_assigned()
      AND target.id=OLD.id));
  IF NOT permitted_ THEN
   RAISE EXCEPTION 'message payload changes require the declared scrub path' USING ERRCODE='AKX02';
  END IF;
 END IF;
 RETURN NEW;
END $$;

-- Each key keeps exactly the row today's readers return as its current marker: a row a reader can return first (a
-- public receipt has a sender), then the newest target, then the newest row. The other rows of the key are deleted.
-- Every marker has its target (message_scope_id_relation_id_fkey).
DELETE FROM public.message stale
USING (
 SELECT mark.id, row_number() OVER (
   PARTITION BY mark.scope_id, mark.kind_id, mark.owner_actor_id, mark.state_key
   ORDER BY mark.owner_actor_id IS NULL AND mark.sender_id IS NULL, target.origin_server_ts DESC,
            mark.origin_server_ts DESC) AS rank
 FROM public.message mark
 JOIN public.message target ON target.scope_id = mark.scope_id AND target.id = mark.relation_id
 WHERE mark.relation_kind IN ('receipt','fully_read')
) ranked
WHERE stale.id = ranked.id AND ranked.rank > 1;

-- From now on a key has one row.
CREATE UNIQUE INDEX idx_message_marker_key ON public.message(scope_id,kind_id,owner_actor_id,state_key) NULLS NOT DISTINCT
  WHERE relation_kind IN ('receipt','fully_read');

-- Moving a marker wakes its room, or its owner for a private row, as inserting one does. A scrub leaves tx as it is.
DROP TRIGGER message_wake ON public.message;
CREATE TRIGGER message_wake AFTER INSERT OR UPDATE OF tx ON public.message FOR EACH ROW EXECUTE FUNCTION public.trg_message_wake();
