-- name: ReadUploadAuthorization :many
WITH requested AS MATERIALIZED (
 SELECT e.id,entity_bucket(e.id) AS bucket_id
 FROM entity e WHERE e.id=ANY(sqlc.arg(owners)::uuid[])
), decisions AS MATERIALIZED (
 SELECT result.* FROM public.authz_evaluate(ARRAY(
  SELECT ROW(r.id,p.privilege)::public.authz_demand FROM requested r
  CROSS JOIN unnest(ARRAY['READ'::public.authz_privilege,sqlc.arg(write_privilege)::public.authz_privilege]) p(privilege)
 ),false) AS result(target,privilege,allowed,proofs)
)
SELECT e.id AS owner,b.entity_id AS bucket_id,b.max_file_size,b.allowed_mime,b.quota_bytes,
 COALESCE((SELECT sum(f.size) FROM file f WHERE f.bucket_id=b.entity_id),0)::bigint AS used_bytes,
 c.default_allowed_mime AS flow_mime,
 COALESCE((SELECT allowed FROM decisions WHERE target=e.id AND privilege='READ'),false)::boolean AS readable,
 COALESCE((SELECT allowed FROM decisions WHERE target=e.id AND privilege=sqlc.arg(write_privilege)::public.authz_privilege),false)::boolean AS writable,
 (CASE WHEN sqlc.arg(visual)::boolean THEN EXISTS(SELECT FROM profile p WHERE p.entity_id=e.id) ELSE false END)::boolean AS has_profile,
 (CASE WHEN sqlc.arg(visual)::boolean THEN COALESCE(c.options->'visual_constraints','[]'::jsonb) ELSE '[]'::jsonb END)::jsonb AS constraints
FROM requested e JOIN storage_bucket b ON b.entity_id=e.bucket_id
JOIN entity_type_config c ON c.entity_type='platform'
OFFSET (SELECT count(*) * 0 FROM decisions);
