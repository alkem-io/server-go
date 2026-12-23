-- Adding a person to a direct or group conversation records their join as a member event, as their leave already is,
-- so a client that saw them leave sees them back after a reload (issue #391).
UPDATE public.attribute_type
SET value_schema=jsonb_set(value_schema,'{properties,membership,enum}','["join","leave","ban"]')
WHERE namespace='native' AND kind='message' AND name='member';
