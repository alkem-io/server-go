-- name: ContactMessageAdmission :one
-- A row only for a recipient the bound actor faces (READ_META, implied by READ on actors), with
-- the verdict of the one gating privilege its kind declares, in the intent's transaction. The kind -> privilege map is
-- data from the caller; a kind it does not name has no gate and is refused.
WITH recipient AS MATERIALIZED (
  SELECT e.id,
         (sqlc.arg(privileges)::text[])[array_position(sqlc.arg(kinds)::text[], e.entity_type::text)] AS privilege
  FROM entity e WHERE e.id = sqlc.arg(recipient)::uuid
), verdict AS MATERIALIZED (
  SELECT v.privilege::text AS privilege, v.allowed
  FROM recipient r CROSS JOIN LATERAL public.authz_evaluate(
    ARRAY[ROW(r.id, 'READ_META'::public.authz_privilege)::public.authz_demand]
      || CASE WHEN r.privilege IS NULL THEN ARRAY[]::public.authz_demand[]
         ELSE ARRAY[ROW(r.id, r.privilege::public.authz_privilege)::public.authz_demand] END, false) v(target, privilege, allowed, proofs)
)
SELECT COALESCE((SELECT bool_or(v.allowed) FROM verdict v WHERE v.privilege = r.privilege), false)::boolean AS allowed
FROM recipient r
WHERE EXISTS (SELECT FROM verdict v WHERE v.privilege = 'READ_META' AND v.allowed);

-- name: InsertContactMessage :one
-- The one immutable native.contact body row, scoped to the recipient actor,
-- with the payload assembled in Go; its origin_server_ts orders after the scope's last message, as
-- InsertNativeMessage does (native_message_write.sql), and a concurrent winner reruns the write (writeScopeMessage).
-- No row is inserted once the sender's own contact rows in the rolling window reach the send limit.
INSERT INTO message(scope_id, kind_id, sender_id, payload, origin_server_ts)
SELECT sqlc.arg(recipient)::uuid, t.id, sqlc.arg(sender)::uuid, sqlc.arg(payload)::jsonb,
       greatest(floor(extract(epoch FROM now()) * 1000)::bigint,
                (SELECT max(m.origin_server_ts) + 1 FROM message m WHERE m.scope_id = sqlc.arg(recipient)::uuid))
FROM attribute_type t WHERE t.namespace = 'native' AND t.name = 'contact' AND t.kind = 'message'
  AND (SELECT count(*) FROM message m WHERE m.sender_id = sqlc.arg(sender)::uuid AND m.kind_id = t.id
       AND m.created_at > now() - make_interval(mins => sqlc.arg(window_minutes)::int)) < sqlc.arg(send_limit)::int
RETURNING id;
