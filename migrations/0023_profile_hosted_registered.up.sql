-- Profile hosted lists require the platform privilege held by registered viewers (#311).
UPDATE public.entity_type_config SET
 read_field_privileges=array_replace(read_field_privileges,
  ROW('hosted','READ')::public.authz_read_field_privilege,ROW('hosted','READ_USERS')::public.authz_read_field_privilege),
 platform_read_fields=array_append(platform_read_fields,'hosted'::public.authz_read_field)
WHERE entity_type IN ('user','organization');
