-- A ban names its actor after the role is gone (#22, decision 6 of public server-go #22: a continuing sync reads only
-- the changed rooms). A write that changes the actor's face (name, avatar, parking, restore) marks the rooms that ban
-- them, found by the banned actor's id through this index rather than a scan of every message.
CREATE INDEX idx_message_member_ban ON public.message(state_key,kind_id) WHERE owner_actor_id IS NULL AND payload->>'membership'='ban';
