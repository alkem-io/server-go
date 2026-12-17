-- A message's newest edit, its reactions and its redactions are read by (relation, kind), newest first: lead the relation
-- index with the kind, so a read of one kind never visits the other kinds of the same event. It replaces the index it
-- extends, so message writes keep the same number of indexes.
DROP INDEX public.idx_message_relation;
CREATE INDEX idx_message_relation ON public.message(relation_id,relation_kind,origin_server_ts) WHERE relation_id IS NOT NULL;
