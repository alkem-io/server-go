-- Native push registrations name their configured app, and a registration made with a device-bound Matrix token names
-- that device, so the send picks the app's sender and the device's logout deletes it (public server-go #264, #270).
-- Nullable columns without defaults change only the catalog.
ALTER TABLE public.push_subscription ADD COLUMN app text, ADD COLUMN device_id text;
-- Each registration's current binding, new at each registration of it: a push's endpoint progress and its feedback
-- name the binding, so a registration bound again, even the same device renewing it, starts afresh and a late answer
-- about the earlier binding leaves it (public server-go #450).
ALTER TABLE public.push_subscription ADD COLUMN binding uuid NOT NULL DEFAULT uuidv7();
-- A Matrix pusher is found by its app id and pushkey: POST /pushers/set ends other people's pushers of the same pair
-- (public server-go #375).
CREATE INDEX idx_push_subscription_pusher ON public.push_subscription(app, (keys->>'pushkey')) WHERE keys ? 'pushkey';
-- A ringing call signal is a fact naming whom its m.mentions name; the call purpose rings whom the ring rules reach, at
-- once, on push only and without a preference control (public server-go #265). A person's account push rules
-- (keywords, changes to the default rules) are internal actor state; a stock Matrix client's HTTP pusher is a push
-- registration of its own class; each event its owner's rules notify them of goes to its gateway through its own
-- purpose (public server-go #375), and so does a receipt that moves its owner's read position, which tells the gateway
-- the owner's counts only.
INSERT INTO public.attribute_type (namespace, name, kind, allowed_entity_types, value_schema, governs, options, actor_only) VALUES
 ('chat', 'call.ringing.v1', 'outbox', '{room}', '{"type":"object","required":["room_id","message_id","operation","refs","authoring","video"],"properties":{"room_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"operation":{"const":"ring"},"mentioned_actor_ids":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"room_mention":{"type":"boolean"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"video":{"type":"boolean"},"expires_ms":{"type":"integer"}},"additionalProperties":false}', 'payload',
  '{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}', false),
 ('chat', 'receipt.advanced.v1', 'outbox', '{room}', '{"type":"object","required":["room_id","reader_id","refs","authoring"],"properties":{"room_id":{"type":"string","format":"uuid"},"reader_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"}},"additionalProperties":false}', 'payload',
  '{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}', false),
 ('core', 'user_conversation_call', 'notification', '{}', NULL, 'value',
  '{"locked":["push"],"category":"messages","channels":["push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.call.ringing.v1"]}', false),
 ('core', 'user_conversation_event', 'notification', '{}', NULL, 'value',
  '{"locked":["push"],"category":"messages","channels":["push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1","chat.message.text.changed.v1","chat.receipt.advanced.v1"]}', false),
 ('native', 'push_rules', 'actor_state', '{}', '{"type":"object","properties":{"content":{"type":"array","items":{"type":"object"}},"enabled":{"type":"object","additionalProperties":{"type":"boolean"}},"actions":{"type":"object","additionalProperties":{"type":"array"}}},"additionalProperties":false}', 'value', '{"clone":false,"internal":true,"self_keyed":true,"keyed":true}', true),
 ('push', 'transport.matrix', 'setting', '{}', '{"type":"object","required":["endpoint"],"properties":{"endpoint":{"type":"string"}}}', 'value',
  '{"class":"pusher","adapter":"matrix","internal":true}', false);
-- A room's tags keep the reader's room rule beside the mute, its actions as written (public server-go #375).
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,tags,additionalProperties,properties,actions}','{"type":"array"}')
WHERE namespace='native' AND kind='actor_state' AND name='room_tags';
-- An edit's text change names its edit event, which a pusher's owner's rules judge and their gateway fetches (#375).
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,edit_id}','{"type":"string","format":"uuid"}')
WHERE namespace='chat' AND kind='outbox' AND name='message.text.changed.v1';
-- Push limits by the user's decision of 2026-12-30 (public server-go #450): a person keeps up to 20 push devices per class,
-- the oldest going first, and the per-minute push budget is gone, so every push is sent.
UPDATE public.entity_type_config
SET options=jsonb_set(options #- '{notifications,push,max_per_minute}','{notifications,push,max_subscriptions_per_user}','20')
WHERE entity_type='platform';
-- A push is exhausted by its endpoints' calls, which a later claim resumes, on any claim; an e-mail still by its five
-- claims. A push given up after a call whose answer was never known keeps that apart from a definite failure, as it may
-- have been shown (public server-go #450).
ALTER TABLE public.notification_delivery DROP CONSTRAINT notification_delivery_check4,
  ADD CONSTRAINT notification_delivery_check4 CHECK (outcome IS DISTINCT FROM 'exhausted' OR attempts=5 OR channel='push'),
  DROP CONSTRAINT notification_delivery_check5,
  ADD CONSTRAINT notification_delivery_check5 CHECK (state<>'dead_letter' OR COALESCE(outcome IN ('expired','exhausted','outcome_unknown'),false));
-- A chat event is one push to each live registration of every class, under the reader's rules (the user, 2027-01-02:
-- '"My recommendation: follow everyone else" yes'), so direct and group chats have no push digest: their digests
-- are e-mail only, and their old push toggles govern nothing (public server-go #450).
UPDATE public.attribute_type SET options=jsonb_set(options #- '{debounce,push}' #- '{defaults,push}','{channels}','["email"]')
WHERE namespace='core' AND kind='notification' AND name IN ('user_conversation_message_direct','user_conversation_message_group');
-- A group chat's mention is no push of its own either, the message's one push carrying it: such a push, or a chat
-- digest's, still queued or to be retried at the upgrade ends unsent, superseded. A comment's mention and every e-mail
-- stay queued (public server-go #450).
UPDATE public.notification_delivery d SET state='suppressed',outcome='superseded',destination=NULL,payload=NULL,updated_at=now()
WHERE d.channel='push' AND d.state IN ('sending','sent_unknown')
  AND (d.purpose IN ('user_conversation_message_direct','user_conversation_message_group') OR d.purpose='mention' AND EXISTS (
    SELECT FROM public.outbox o JOIN public.room r ON r.id=o.aggregate_id WHERE o.id=d.outbox_id AND r.kind='group'));
