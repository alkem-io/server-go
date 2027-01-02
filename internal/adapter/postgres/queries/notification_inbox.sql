-- name: NotificationInbox :many
-- One span of the inbox: the first span rows the retention cap keeps after the cursor and the named filters keep, each
-- listed when the reader may read its sources. Only the span's rows are source-checked; the caller reads the next span
-- after its last row until the page is full. A NULL span is every kept row (unpaged reads).
WITH retained AS MATERIALIZED (
    SELECT n.* FROM notification n
    WHERE n.recipient_id=sqlc.arg(recipient)::uuid
      AND n.created_at>=transaction_timestamp()-make_interval(days=>sqlc.arg(inbox_days)::int)
    ORDER BY n.created_at DESC,n.id DESC
    LIMIT sqlc.arg(inbox_cap)::int
), purposes AS MATERIALIZED (
    -- the retained rows' distinct purposes, each read once by its key into one row of arrays that every retained row
    -- indexes by position: no row reads its purpose again and no plan rescans the retained rows once per purpose
    SELECT array_agg(purpose.id) AS ids,array_agg(purpose.name) AS names,array_agg(purpose.options) AS options
    FROM attribute_type purpose
    WHERE (purpose.id,purpose.kind) IN (SELECT DISTINCT r.type_id,r.type_kind FROM retained r)
), candidates AS MATERIALIZED (
    SELECT n.id,n.created_at,n.payload,n.state,n.read_at,purpose.name AS type,purpose.options
    FROM retained n
    CROSS JOIN LATERAL (
        SELECT ((SELECT p.names FROM purposes p)[x.at])::text AS name,((SELECT p.options FROM purposes p)[x.at])::jsonb AS options
        FROM (SELECT array_position((SELECT p.ids FROM purposes p),n.type_id) AS at) x WHERE x.at IS NOT NULL
        OFFSET 0
    ) purpose
    -- named states keep those; without them a page hides archived rows and an unpaged read keeps every state
    WHERE CASE WHEN COALESCE(cardinality(sqlc.narg(states)::text[]),0)=0
               THEN sqlc.narg(page_limit)::int IS NULL OR n.state<>'archived'
               ELSE n.state=ANY(sqlc.narg(states)::text[]) END
      AND (COALESCE(cardinality(sqlc.narg(categories)::text[]),0)=0
           OR (purpose.options->>'category')::text=ANY(sqlc.narg(categories)::text[]))
      -- the source's own space, as the payload names it
      AND (sqlc.narg(space)::uuid IS NULL OR n.payload#>'{refs,spaces}' ? sqlc.narg(space)::text)
      AND (sqlc.narg(after_created)::timestamptz IS NULL
           OR (n.created_at,n.id)<(sqlc.narg(after_created)::timestamptz,sqlc.narg(after_id)::uuid))
    ORDER BY n.created_at DESC,n.id DESC
    LIMIT sqlc.narg(span)::int
), sources AS MATERIALIZED (
    SELECT n.id,n.created_at,n.payload,n.state,n.read_at,n.type,(n.options->>'category')::text AS category,
           needed.contact, contact_scope.scope_id AS contact_scope,
           n.options ? 'source_privilege' AS has_source_privilege,
           COALESCE((n.options->>'source_privilege')::authz_privilege,sqlc.arg(privilege)::authz_privilege) AS privilege
    FROM candidates n
    CROSS JOIN LATERAL (
        SELECT n.options->'source_kinds' ? sqlc.arg(contact_source)::text
          AND n.payload#>>'{refs,messages,0}' IS NOT NULL AS contact
    ) needed
    LEFT JOIN LATERAL (
        SELECT contact_scope_message.scope_id
        FROM message contact_scope_message
        WHERE needed.contact AND contact_scope_message.id=(n.payload#>>'{refs,messages,0}')::uuid
          AND public.actor_active(contact_scope_message.sender_id)
        OFFSET 0
    ) contact_scope ON true
), source_refs AS MATERIALIZED (
    SELECT id,created_at,jsonb_array_elements_text(
        COALESCE(payload#>'{refs,spaces}',
                 CASE WHEN has_source_privilege THEN payload#>'{refs,organizations}' END,
                 '[]') || COALESCE(payload#>'{refs,rooms}','[]'))::uuid AS source_id,privilege
    FROM sources
    UNION ALL SELECT id,created_at,contact_scope,sqlc.arg(privilege)::authz_privilege FROM sources WHERE contact
), readable AS MATERIALIZED (
    SELECT v.target,v.privilege FROM authz_evaluate(ARRAY(SELECT DISTINCT ROW(source_id,privilege)::authz_demand
                                             FROM source_refs WHERE source_id IS NOT NULL),false) v(target,privilege,allowed,proofs)
    WHERE v.allowed
), page AS MATERIALIZED (
    -- a row is listed when each of its sources is readable; position counts the listed rows
    SELECT n.*,hidden.id IS NULL AS listed,
           row_number() OVER (PARTITION BY hidden.id IS NULL ORDER BY n.created_at DESC,n.id DESC) AS position
    FROM sources n
    LEFT JOIN (
        SELECT DISTINCT s.created_at,s.id FROM source_refs s
        WHERE NOT EXISTS (SELECT FROM readable v WHERE v.target=s.source_id AND v.privilege=s.privilege)
    ) hidden ON (hidden.created_at,hidden.id)=(n.created_at,n.id)
)
SELECT n.id,n.type,n.category,n.payload,n.state,n.created_at,n.read_at,n.listed::boolean AS listed,
       COALESCE(contact.body,'')::text AS contact_body,(contact.id IS NOT NULL)::boolean AS has_contact,
       COALESCE(msg.body,'')::text AS message_text,(msg.body IS NOT NULL)::boolean AS has_message_text,
       COALESCE(msg.media_type,'')::text AS message_media_type,COALESCE(msg.filename,'')::text AS message_filename
FROM page n
LEFT JOIN LATERAL (
    SELECT contact_body_message.id,(contact_body_message.payload->>'body')::text AS body
    FROM message contact_body_message
    WHERE sqlc.arg(with_payload)::boolean AND n.listed AND n.position<sqlc.narg(page_limit)::int
      AND n.contact_scope IS NOT NULL
      AND contact_body_message.id=(n.payload#>>'{refs,messages,0}')::uuid
      AND contact_body_message.scope_id=n.contact_scope
    OFFSET 0
) contact ON true
LEFT JOIN LATERAL (
    SELECT (CASE WHEN sqlc.arg(with_message_text)::boolean THEN COALESCE(edit.body,m.payload->>'body') END)::text AS body,
           m.payload->>'media_type' AS media_type,m.payload->>'filename' AS filename
    FROM message m
    LEFT JOIN LATERAL (
        SELECT e.payload->>'body' AS body FROM message e
        WHERE sqlc.arg(with_message_text)::boolean
          AND e.relation_id=m.id AND e.scope_id=m.scope_id AND e.relation_kind='replace'
          AND e.owner_actor_id IS NULL AND e.payload ? 'body' AND NOT message_redacted(e.id)
        ORDER BY e.origin_server_ts DESC LIMIT 1
    ) edit ON true
    WHERE (sqlc.arg(with_message_text)::boolean OR sqlc.arg(with_message_media_kind)::boolean)
      AND n.listed AND n.position<sqlc.narg(page_limit)::int
      AND n.payload#>>'{refs,messages,0}' IS NOT NULL AND n.payload#>>'{refs,rooms,0}' IS NOT NULL
      AND m.id=(n.payload#>>'{refs,messages,0}')::uuid AND m.scope_id=(n.payload#>>'{refs,rooms,0}')::uuid
      AND m.owner_actor_id IS NULL AND m.payload ? 'body' AND NOT message_redacted(m.id)
    OFFSET 0
) msg ON true
-- a page stops at the row that holds its last needed listed row: rows after it are not sent
WHERE sqlc.narg(page_limit)::int IS NULL OR (n.created_at,n.id)>=COALESCE(
    (SELECT (last_listed.created_at,last_listed.id) FROM page last_listed WHERE last_listed.listed AND last_listed.position=sqlc.narg(page_limit)::int),
    (n.created_at,n.id))
ORDER BY n.created_at DESC,n.id DESC;

-- name: MarkNotificationInbox :execrows
UPDATE notification SET state=sqlc.arg(state)::text,
    read_at=CASE WHEN sqlc.arg(state)::text='unread' THEN NULL ELSE COALESCE(read_at,transaction_timestamp()) END
WHERE recipient_id=sqlc.arg(recipient)::uuid AND id=ANY(sqlc.arg(ids)::uuid[])
  AND state IS DISTINCT FROM sqlc.arg(state)::text
  AND (NOT sqlc.arg(only_unread)::boolean OR state='unread');
