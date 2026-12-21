-- An edit notifies the people its top-level m.mentions names, Matrix's newly mentioned: the edit event carries them,
-- and the mention purpose takes the edit event as a source. The edit event names its author in refs, so erasing the
-- author suppresses the edit's deliveries as it does the message's.
UPDATE public.attribute_type
SET value_schema=jsonb_set(jsonb_set(jsonb_set(value_schema,'{properties,mentioned_actor_ids}','{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}'),
      '{properties,refs}','{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false}'),
      '{required}','["room_id","message_id","refs","authoring"]'),
    options=jsonb_set(options,'{bindings,notifications}','{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}')
WHERE namespace='chat' AND kind='outbox' AND name='message.text.changed.v1';
UPDATE public.attribute_type SET options=jsonb_set(options,'{source_kinds}',options->'source_kinds'||'["chat.message.text.changed.v1"]')
WHERE namespace='core' AND kind='notification' AND name='mention';
-- Edits published before this binding never reach notification intake. Without the mark, the retention sweep would audit
-- each of them as abandoned.
UPDATE public.outbox SET notification_intake_complete=true
WHERE kind='chat.message.text.changed.v1' AND published_at IS NOT NULL;
