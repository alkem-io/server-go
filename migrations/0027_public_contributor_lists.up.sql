-- A post's contributor lists and counts are read under the post's own READ, as the space roster is, each contributor
-- still under its own READ_META; they no longer ask platform READ_USERS (user 2026-12-17, #172).
UPDATE public.entity_type_config SET
 read_field_privileges = array_remove(array_remove(read_field_privileges,
  ROW('contributors','READ_USERS')::public.authz_read_field_privilege),
  ROW('counts','READ_USERS')::public.authz_read_field_privilege),
 platform_read_fields = NULL
WHERE entity_type = 'post';
