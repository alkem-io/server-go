-- A private row (a read marker or private receipt) concerns only its owner, so it wakes the owner's waiting syncs
-- instead of every sync watching its room. Only the hint expression of the existing trigger changes.
CREATE OR REPLACE FUNCTION public.trg_message_wake() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 -- Room or owner hints reach listeners only on commit.
 PERFORM pg_notify('native_stream',COALESCE(NEW.owner_actor_id,NEW.scope_id)::text);
 RETURN NULL;
END $$;
