-- Restore the form title and description limits (#208).
UPDATE public.attribute_type
SET value_schema=jsonb_set(jsonb_set(value_schema,'{properties,title,maxLength}','512'),'{properties,description,maxLength}','2048')
WHERE namespace='post_kind' AND name='form_response_defaults' AND kind='setting';
