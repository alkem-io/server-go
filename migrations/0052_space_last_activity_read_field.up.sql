-- A Space's lastActivityAt is read under its own label, at activityScore's tier (the read tier, without an override).
UPDATE public.entity_type_config
SET read_projection.fields = (read_projection).fields || ROW('lastActivityAt', '{lastActivityAt}')::public.authz_read_field_path
WHERE entity_type = 'space';
