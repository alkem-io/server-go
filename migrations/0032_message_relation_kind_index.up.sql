-- A message's newest edit, its reactions and its redactions are read by (relation, kind), newest first: lead the relation
-- index with the kind, so a read of one kind never visits the other kinds of the same event. It replaces the index it
-- extends, so message writes keep the same number of indexes.
-- The new index is built under another name and swapped in last. The build then blocks only writes to message, as the
-- earlier index migrations did, and the table is locked against reads only for the drop and the rename. Dropping the old
-- index first would hold that lock for the whole build, because the migration is one transaction.
CREATE INDEX idx_message_relation_next ON public.message(relation_id,relation_kind,origin_server_ts) WHERE relation_id IS NOT NULL;
DROP INDEX public.idx_message_relation;
ALTER INDEX public.idx_message_relation_next RENAME TO idx_message_relation;
