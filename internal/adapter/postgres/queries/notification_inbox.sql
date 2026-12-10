-- name: NotificationInbox :many
WITH retained AS MATERIALIZED (
    SELECT n.* FROM notification n
    WHERE n.recipient_id=sqlc.arg(recipient)::uuid
      AND n.created_at>=transaction_timestamp()-make_interval(days=>sqlc.arg(inbox_days)::int)
    ORDER BY n.created_at DESC,n.id DESC
    LIMIT sqlc.arg(inbox_cap)::int
), contact_sources AS MATERIALIZED (
    SELECT n.id,n.created_at,m.scope_id,(m.payload->>'body')::text AS body
    FROM retained n JOIN attribute_type purpose ON purpose.id=n.type_id
    LEFT JOIN message m ON m.id=(n.payload#>>'{refs,messages,0}')::uuid AND public.actor_active(m.sender_id)
    WHERE purpose.options->'source_kinds' ? sqlc.arg(contact_source)::text AND n.payload#>>'{refs,messages,0}' IS NOT NULL
), source_refs AS MATERIALIZED (
    SELECT n.id,n.created_at,source.id::uuid AS source_id,
           COALESCE((purpose.options->>'source_privilege')::authz_privilege,sqlc.arg(privilege)::authz_privilege) AS privilege
    FROM retained n JOIN attribute_type purpose ON purpose.id=n.type_id
    CROSS JOIN LATERAL jsonb_array_elements_text(
        COALESCE(n.payload#>'{refs,spaces}',
                 CASE WHEN purpose.options ? 'source_privilege' THEN n.payload#>'{refs,organizations}' END,
                 '[]') || COALESCE(n.payload#>'{refs,rooms}','[]')) source(id)
    UNION ALL SELECT id,created_at,scope_id,sqlc.arg(privilege)::authz_privilege FROM contact_sources
), readable AS MATERIALIZED (
    SELECT v.target,v.privilege FROM authz_evaluate(ARRAY(SELECT DISTINCT ROW(source_id,privilege)::authz_demand
                                             FROM source_refs WHERE source_id IS NOT NULL),false) v(target,privilege,allowed,proofs)
    WHERE v.allowed
)
SELECT n.id,purpose.name AS type,(purpose.options->>'category')::text AS category,n.payload,n.state,n.created_at,n.read_at,COALESCE(c.body,'')::text AS contact_body,(c.scope_id IS NOT NULL)::boolean AS has_contact
FROM retained n JOIN attribute_type purpose ON purpose.id=n.type_id AND purpose.kind=n.type_kind
LEFT JOIN contact_sources c ON (c.created_at,c.id)=(n.created_at,n.id)
WHERE NOT EXISTS (SELECT FROM source_refs s WHERE (s.created_at,s.id)=(n.created_at,n.id)
    AND NOT EXISTS (SELECT FROM readable v WHERE v.target=s.source_id AND v.privilege=s.privilege))
ORDER BY n.created_at DESC,n.id DESC;

-- name: MarkNotificationInbox :execrows
UPDATE notification SET state=sqlc.arg(state)::text,
    read_at=CASE WHEN sqlc.arg(state)::text='unread' THEN NULL ELSE COALESCE(read_at,transaction_timestamp()) END
WHERE recipient_id=sqlc.arg(recipient)::uuid AND id=ANY(sqlc.arg(ids)::uuid[])
  AND state IS DISTINCT FROM sqlc.arg(state)::text
  AND (NOT sqlc.arg(only_unread)::boolean OR state='unread');
