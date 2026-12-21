-- An edit notifies the people its top-level m.mentions names, Matrix's newly mentioned: the edit event carries them,
-- and the mention purpose takes the edit event as a source.
UPDATE public.attribute_type
SET value_schema=jsonb_set(value_schema,'{properties,mentioned_actor_ids}','{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}'),
    options=jsonb_set(options,'{bindings,notifications}','{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}')
WHERE namespace='chat' AND kind='outbox' AND name='message.text.changed.v1';
UPDATE public.attribute_type SET options=jsonb_set(options,'{source_kinds}',options->'source_kinds'||'["chat.message.text.changed.v1"]')
WHERE namespace='core' AND kind='notification' AND name='mention';
