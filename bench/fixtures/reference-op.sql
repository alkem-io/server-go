SELECT has_privilege(
  '10000000-0000-4000-8000-000000000001'::uuid,
  '10000000-0000-4000-8000-000000000003'::uuid,
  'READ'
) AS reference_read;
SELECT count(*) AS reference_credential_count
FROM credential
WHERE resource_id = '10000000-0000-4000-8000-000000000003'::uuid;
