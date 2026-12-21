-- Licence plans are defined under the licensing node's own grants (the Platform Settings Admin), not platform-wide CRUD.
UPDATE public.inheritance SET excluded = '{CREATE,UPDATE,DELETE}' WHERE id = 2;
-- Renaming a user, organization or virtual contributor needs UPDATE_NAMEID on it, held by its own admins.
UPDATE public.entity_type_config SET options = jsonb_set(options, '{handle_rename_requires}', '["UPDATE_NAMEID"]')
WHERE entity_type IN ('user', 'organization', 'virtual_contributor');
