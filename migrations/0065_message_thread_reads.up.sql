-- alkem-io/server-go#237: the thread list with include=participated starts from the reader's own roots and thread
-- replies in the room, so it reads what their participation bounds.
CREATE INDEX idx_message_room_sender ON public.message(scope_id, sender_id)
  WHERE state_key IS NULL AND (relation_kind IS NULL OR relation_kind = 'reply');

-- A reply, reaction or edit redacted or erased before this loses what hangs below it, as one redacted or erased from now
-- on does (DeleteNativeRelationsBelow): a redaction's target, or a message erased with its sender (down to its refs, and
-- not redacted: the edit of a redacted chain root keeps what hangs below it). The stub and its redactions stay, and
-- nothing goes below a chain root.
WITH RECURSIVE stub(id) AS (
  SELECT r.relation_id FROM public.message r WHERE r.relation_kind = 'redaction'
  UNION
  SELECT t.id FROM public.message t
  WHERE t.payload = jsonb_build_object('refs', t.payload->'refs') AND NOT public.message_redacted(t.id)
), below(id) AS (
  SELECT m.id FROM stub JOIN public.message t ON t.id = stub.id
  JOIN public.message m ON m.relation_id = t.id AND m.relation_kind IN ('reaction', 'replace')
  WHERE t.reply_root_id IS NOT NULL OR t.relation_kind IN ('reaction', 'replace')
  UNION
  SELECT m.id FROM below JOIN public.message m ON m.relation_id = below.id AND m.relation_kind IN ('reaction', 'replace', 'redaction')
)
DELETE FROM public.message WHERE id IN (SELECT id FROM below);

-- Each reaction and edit names the root of its chain (its target's root, else the target's thread root, else the target),
-- written once by the insert, so the recursive relations page of a root reads them by one key. Existing rows get it here;
-- the header guard refuses every header change, so it is suspended for this one write.
ALTER TABLE public.message ADD COLUMN relation_root_id uuid;
ALTER TABLE public.message DISABLE TRIGGER message_identity;
WITH RECURSIVE chain(id, root) AS (
  SELECT m.id, COALESCE(target.reply_root_id, target.id)
  FROM public.message m JOIN public.message target ON target.id = m.relation_id
  WHERE m.relation_kind IN ('reaction', 'replace')
    AND target.relation_kind IS DISTINCT FROM 'reaction' AND target.relation_kind IS DISTINCT FROM 'replace'
  UNION ALL
  SELECT m.id, chain.root
  FROM chain JOIN public.message m ON m.relation_id = chain.id AND m.relation_kind IN ('reaction', 'replace')
)
UPDATE public.message m SET relation_root_id = chain.root FROM chain WHERE m.id = chain.id;
ALTER TABLE public.message ENABLE TRIGGER message_identity;
ALTER TABLE public.message ADD FOREIGN KEY (scope_id, relation_root_id) REFERENCES public.message(scope_id, id);
CREATE INDEX idx_message_relation_root ON public.message(relation_root_id, relation_kind, origin_server_ts)
  WHERE relation_root_id IS NOT NULL;
