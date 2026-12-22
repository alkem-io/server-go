-- The presence read keeps only each peer's sync deliveries used in the last ~90 s. Carry the last use in the per-actor
-- index, so that read visits those rows instead of every delivery the peer started in the last 7 days. The leading
-- columns stay, so every current reader of the index keeps it. Built under another name and swapped in, as 0032 is.
CREATE INDEX idx_eaa_actor_next ON public.entity_actor_attribute(actor_id, attribute_type_id, updated_at);
DROP INDEX public.idx_eaa_actor;
ALTER INDEX public.idx_eaa_actor_next RENAME TO idx_eaa_actor;
