-- The platform top-bar logo id a settings administrator chooses (platform_settings.logo). client-web owns the list
-- of ids and renders the standard mark for an unset or unknown one, so the server only bounds the string. The key
-- has no default value: a default would be written into every later settings save and reset the chosen logo.
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,logo}','{"type":"string","maxLength":64}')
WHERE namespace='core' AND kind='setting' AND name='platform_settings';
