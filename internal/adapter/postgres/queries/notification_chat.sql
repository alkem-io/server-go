-- name: NotificationChatSource :one
SELECT r.kind::text AS room_kind, parent.id AS parent_id, parent.entity_type::text AS parent_type,
       author.id AS author_id, author.entity_type::text AS author_type,
       -- A pushed edit's own text; a message's latest.
       COALESCE(CASE WHEN sqlc.narg(edit_id)::uuid IS NOT NULL THEN pushed_edit.payload->>'body' END,edit.body,m.payload->>'body','')::text AS body,
       -- The pushed event's own text, which a Matrix pusher's rules read: an edit's, else the message as sent.
       COALESCE(CASE WHEN sqlc.narg(edit_id)::uuid IS NOT NULL THEN pushed_edit.payload->>'body' ELSE m.payload->>'body' END,'')::text AS event_body,
       reply.sender_id AS reply_author,
       COALESCE(m.payload->>'text_type'='notice',false)::boolean AS notice,
       COALESCE(room_profile.display_name,'')::text AS room_name,
       -- The pushed event's intentional mentions as stored: an edit's own, a message's, a call signal's m.mentions.
       (CASE WHEN sqlc.narg(edit_id)::uuid IS NOT NULL THEN pushed_edit.payload->'mentions'
             ELSE COALESCE(m.payload->'mentions',m.payload#>'{content,m.mentions}') END)::jsonb AS mentions,
       -- The room's joined members, which room_member_count matches (Synapse's count, the sync summary's).
       (SELECT count(DISTINCT c.actor_id) FROM credential c
        WHERE c.resource_id=r.id AND c.role::public.authz_relation=ANY(ARRAY['member','admin']::public.authz_relation[])
          AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp()) AND public.actor_active(c.actor_id))::bigint AS joined
FROM message m JOIN room r ON r.id=m.scope_id
LEFT JOIN profile room_profile ON room_profile.entity_id=r.id
JOIN entity room_entity ON room_entity.id=r.id
JOIN entity parent ON parent.id=room_entity.parent_id
JOIN entity author ON author.id=m.sender_id
LEFT JOIN message pushed_edit ON pushed_edit.id=sqlc.narg(edit_id)::uuid AND pushed_edit.relation_id=m.id
LEFT JOIN message reply ON reply.id=sqlc.narg(reply_to)::uuid AND reply.scope_id=r.id
                         AND NOT message_redacted(reply.id)
LEFT JOIN LATERAL (
    SELECT e.payload->>'body' AS body FROM message e
    WHERE e.relation_id=m.id AND e.scope_id=m.scope_id AND e.relation_kind='replace'
      AND e.owner_actor_id IS NULL AND e.payload ? 'body' AND NOT message_redacted(e.id)
    ORDER BY e.origin_server_ts DESC LIMIT 1
) edit ON true
WHERE m.id=sqlc.arg(message_id)::uuid AND r.id=sqlc.arg(room_id)::uuid
  AND NOT message_redacted(m.id) AND public.actor_active(author.id)
  -- A pushed edit that is gone or redacted is no source: its push is dropped as a removed message's is.
  AND (sqlc.narg(edit_id)::uuid IS NULL OR (pushed_edit.id IS NOT NULL AND NOT message_redacted(pushed_edit.id)));

-- name: RemoveChatNotificationRows :many
WITH target AS MATERIALIZED (
    SELECT m.id,m.sender_id FROM message m WHERE m.id=sqlc.arg(message_id)::uuid
), copies AS (
    UPDATE notification_delivery d SET state='suppressed',outcome='source_removed',
        destination=NULL,payload=NULL,updated_at=now()
    FROM outbox o,attribute_type purpose
    WHERE d.outbox_id=o.id AND purpose.kind='notification' AND purpose.name=d.purpose
      AND o.kind=ANY(sqlc.arg(source_kinds)::text[]) AND o.payload->>'message_id'=sqlc.arg(message_id)::uuid::text
      AND d.state IN ('sending','sent_unknown')
      AND purpose.options#>>ARRAY['debounce',d.channel,'mode'] IS DISTINCT FROM 'digest'
), removed AS (
    DELETE FROM notification n USING target t
    WHERE (n.payload#>'{refs,actors}') @> to_jsonb(ARRAY[t.sender_id])
      AND (n.payload#>'{refs,messages}') ? t.id::text
    RETURNING n.recipient_id
)
SELECT DISTINCT recipient_id FROM removed;

-- name: NotificationDigestRooms :many
-- Resolve the recipient's room keys before asking for READ verdicts.
WITH settings AS MATERIALIZED (
    SELECT viewer.first_name, viewer_profile.display_name AS viewer_name, purpose.options, preference.email, preference.push
    FROM "user" viewer
    CROSS JOIN attribute_type purpose
    LEFT JOIN profile viewer_profile ON viewer_profile.entity_id=viewer.id
    LEFT JOIN notification_preference preference ON preference.user_id=viewer.id AND preference.purpose_id=purpose.id
    WHERE viewer.id=sqlc.arg(recipient)::uuid AND purpose.kind='notification' AND purpose.name=sqlc.arg(purpose)::text
), rooms AS MATERIALIZED (
    SELECT candidate.id,candidate.kind,candidate.pair_key
    FROM room candidate
    WHERE EXISTS (SELECT FROM settings) AND candidate.kind::text=ANY(sqlc.arg(room_kinds)::text[])
      AND candidate.id=ANY(ARRAY(
          SELECT e.id FROM entity e
          WHERE e.parent_id=ANY(ARRAY(SELECT id FROM entity WHERE entity_type='messaging'))
            AND e.id=ANY(ARRAY(
                SELECT c.resource_id FROM credential c
                WHERE c.actor_id=sqlc.arg(recipient)::uuid AND c.resource_type='room'
                  AND c.role::public.authz_relation=ANY(ARRAY['member','admin']::public.authz_relation[])
                  AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp())
            ))
      ))
), readable AS MATERIALIZED (
    SELECT r.id, CASE WHEN r.kind='direct' AND r.pair_key IS NOT NULL THEN
        CASE WHEN split_part(r.pair_key,':',1)=sqlc.arg(recipient)::uuid::text THEN split_part(r.pair_key,':',2)::uuid
             ELSE split_part(r.pair_key,':',1)::uuid END END AS peer_id
    FROM (SELECT array_agg(ROW(id,sqlc.arg(privilege)::authz_privilege)::authz_demand) AS demands FROM rooms HAVING count(*)>0) d
    CROSS JOIN LATERAL authz_native_check(authz_subject_of(sqlc.arg(recipient)::uuid,sqlc.arg(recipient)::uuid),d.demands,false) v
    JOIN rooms r ON r.id=v.target
    WHERE v.allowed
), faces AS MATERIALIZED (
    SELECT p.entity_id,p.display_name FROM profile p
    WHERE p.entity_id=ANY(ARRAY(SELECT id FROM readable UNION SELECT peer_id FROM readable WHERE peer_id IS NOT NULL))
), members AS MATERIALIZED (
    -- Each room's joined members, which room_member_count matches (Synapse's count, the sync summary's).
    SELECT c.resource_id,count(DISTINCT c.actor_id) AS joined FROM credential c
    WHERE c.resource_id=ANY(ARRAY(SELECT id FROM readable))
      AND c.role::public.authz_relation=ANY(ARRAY['member','admin']::public.authz_relation[])
      AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp()) AND public.actor_active(c.actor_id)
    GROUP BY c.resource_id
)
SELECT r.id,COALESCE(members.joined,0)::bigint AS joined,COALESCE(peer.display_name,profile.display_name,'')::text AS name,settings.options,
       settings.email,settings.push,COALESCE(settings.first_name,'')::text AS first_name,
       COALESCE(settings.viewer_name,'')::text AS viewer_name
FROM readable r CROSS JOIN settings
LEFT JOIN faces profile ON profile.entity_id=r.id
LEFT JOIN faces peer ON peer.entity_id=r.peer_id
LEFT JOIN members ON members.resource_id=r.id
ORDER BY r.id;
