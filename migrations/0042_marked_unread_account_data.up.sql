-- A reader's manual "mark as unread" flag for a room: the stable Matrix room account data m.marked_unread (v1.12),
-- kept per reader per room like the room's tags and delivered in classic and sliding sync (read-state decision R3).
INSERT INTO public.attribute_type (namespace,name,kind,allowed_entity_types,value_schema,governs,options,actor_only) VALUES
 ('native','marked_unread','actor_state','{}','{"type":"object","required":["unread"],"properties":{"unread":{"type":"boolean"}},"additionalProperties":false}','value','{"clone":false,"internal":true,"self_keyed":true,"keyed":true}','t');
