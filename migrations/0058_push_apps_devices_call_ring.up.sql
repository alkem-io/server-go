-- Native push registrations name their configured app, and a registration made with a device-bound Matrix token names
-- that device, so the send picks the app's APNs topic, host and key and the device's logout deletes it (public server-go
-- #264, #270). Nullable columns without defaults change only the catalog.
ALTER TABLE public.push_subscription ADD COLUMN app text, ADD COLUMN device_id text;
-- A Matrix pusher is found by its app id and pushkey: POST /pushers/set ends other people's pushers of the same pair
-- (public server-go #375).
CREATE INDEX idx_push_subscription_pusher ON public.push_subscription(app, (keys->>'pushkey')) WHERE keys ? 'pushkey';
-- A ringing call signal is a fact; the call purpose rings the other members of a direct or group room at once, on push
-- only and without a preference control (public server-go #265).
INSERT INTO public.attribute_type (namespace, name, kind, allowed_entity_types, value_schema, governs, options) VALUES
 ('chat', 'call.ringing.v1', 'outbox', '{room}', '{"type":"object","required":["room_id","message_id","refs","authoring","video"],"properties":{"room_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"video":{"type":"boolean"},"expires_ms":{"type":"integer"}},"additionalProperties":false}', 'payload',
  '{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}'),
 ('core', 'user_conversation_call', 'notification', '{}', NULL, 'value',
  '{"locked":["push"],"category":"messages","channels":["push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.call.ringing.v1"]}');
-- A person's account-level push rules (keywords, changes to the server default rules) are internal actor state, never
-- on the wire; a stock Matrix client's HTTP pusher is a push registration of its own class; each event a pusher's owner
-- is notified of goes to its push gateway through its own purpose (public server-go #375, seed decision 2026-12-29).
INSERT INTO public.attribute_type (namespace, name, kind, allowed_entity_types, value_schema, governs, options, actor_only) VALUES
 ('native', 'push_rules', 'actor_state', '{}', '{"type":"object","properties":{"content":{"type":"array","items":{"type":"object"}},"enabled":{"type":"object","additionalProperties":{"type":"boolean"}},"actions":{"type":"object","additionalProperties":{"type":"array"}}},"additionalProperties":false}', 'value', '{"clone":false,"internal":true,"self_keyed":true,"keyed":true}', true),
 ('push', 'transport.matrix', 'setting', '{}', '{"type":"object","required":["endpoint"],"properties":{"endpoint":{"type":"string"}}}', 'value',
  '{"class":"pusher","adapter":"matrix","internal":true}', false),
 ('core', 'user_conversation_event', 'notification', '{}', NULL, 'value',
  '{"locked":["push"],"category":"messages","channels":["push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1","chat.message.text.changed.v1","chat.call.ringing.v1"]}', false);
-- An edit's text change names its edit event, the event a pusher's owner's rules evaluate and their gateway fetches: an
-- edit newly mentioning them notifies them (public server-go #375).
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,edit_id}','{"type":"string","format":"uuid"}')
WHERE namespace='chat' AND kind='outbox' AND name='message.text.changed.v1';
-- Push limits by the user's decision of 2026-12-30 (public server-go #450): a person keeps up to 20 push devices per class,
-- the oldest going first, and the per-minute push budget is gone, so every push is sent.
UPDATE public.entity_type_config
SET options=jsonb_set(options #- '{notifications,push,max_per_minute}','{notifications,push,max_subscriptions_per_user}','20')
WHERE entity_type='platform';
