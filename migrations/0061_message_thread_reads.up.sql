-- alkem-io/server-go#237: the Matrix thread list with include=participated starts from the reader's own messages in the
-- room, the roots they wrote and their thread replies, so it reads what the reader's participation bounds, never the
-- room's other threads.
CREATE INDEX idx_message_room_sender ON public.message(scope_id, sender_id) INCLUDE (id, reply_root_id)
  WHERE state_key IS NULL AND (relation_kind IS NULL OR relation_kind = 'reply');

-- The recursive relations page of a root reads the root's reactions and edits at every level by one key: each reaction
-- and edit names the root of its chain (its target's root, else the target's thread root, else the target), written once
-- by the insert. Existing rows get it here, each from its target's; the header guard refuses every header change, so it
-- is suspended for this one write only.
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
