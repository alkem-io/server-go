-- Native push registrations name their configured app, and a registration made with a device-bound Matrix token names
-- that device, so the send picks the app's APNs topic, host and key and the device's logout deletes it (public server-go
-- #264, #270). Nullable columns without defaults change only the catalog.
ALTER TABLE public.push_subscription ADD COLUMN app text, ADD COLUMN device_id text;
-- A ringing call signal is a fact; the call purpose rings the other members of a direct or group room at once, on push
-- only and without a preference control (public server-go #265).
INSERT INTO public.attribute_type (namespace, name, kind, allowed_entity_types, value_schema, governs, options) VALUES
 ('chat', 'call.ringing.v1', 'outbox', '{room}', '{"type":"object","required":["room_id","message_id","refs","authoring","video"],"properties":{"room_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"video":{"type":"boolean"}},"additionalProperties":false}', 'payload',
  '{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}'),
 ('core', 'user_conversation_call', 'notification', '{}', NULL, 'value',
  '{"locked":["push"],"category":"messages","channels":["push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.call.ringing.v1"]}');
