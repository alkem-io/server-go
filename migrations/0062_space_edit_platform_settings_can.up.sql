-- A Space's editPlatformSettings can flag holds ACCOUNT_LICENSE_MANAGE on the space itself (#188).
UPDATE public.entity_type_config
SET read_can_rules = read_can_rules || ROW(NULL,'editPlatformSettings',NULL,
  ARRAY[ROW('self','ACCOUNT_LICENSE_MANAGE')::public.authz_read_can_operand],
  '{Node,Space}'::public.authz_read_context[])::public.authz_read_can_rule
WHERE entity_type = 'space';
