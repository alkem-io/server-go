-- A Space's classifications belong to its public profile, like its tags: callers who see the profile read them.
UPDATE public.entity_type_config
SET read_field_privileges = read_field_privileges || ROW('core.classification', 'READ_META')::public.authz_read_field_privilege,
  read_meta_fields = read_meta_fields || 'classifications'::public.authz_read_field
WHERE entity_type = 'space';
