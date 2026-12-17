-- name: NotificationChatSource :one
SELECT r.kind::text AS room_kind, parent.id AS parent_id, parent.entity_type::text AS parent_type,
       author.id AS author_id, author.entity_type::text AS author_type,
       COALESCE(m.payload->>'body','')::text AS body, reply.sender_id AS reply_author
FROM message m JOIN room r ON r.id=m.scope_id
JOIN entity room_entity ON room_entity.id=r.id
JOIN entity parent ON parent.id=room_entity.parent_id
JOIN entity author ON author.id=m.sender_id
LEFT JOIN message reply ON reply.id=sqlc.narg(reply_to)::uuid AND reply.scope_id=r.id
                         AND NOT message_redacted(reply.id)
WHERE m.id=sqlc.arg(message_id)::uuid AND r.id=sqlc.arg(room_id)::uuid
  AND NOT message_redacted(m.id) AND public.actor_active(author.id);

-- name: RemoveChatNotificationRows :many
WITH target AS MATERIALIZED (
    SELECT m.id,m.sender_id FROM message m WHERE m.id=sqlc.arg(message_id)::uuid
), copies AS (
    UPDATE notification_delivery d SET state='suppressed',outcome='source_removed',
        destination=NULL,payload=NULL,updated_at=now()
    FROM outbox o,attribute_type purpose
    WHERE d.outbox_id=o.id AND purpose.kind='notification' AND purpose.name=d.purpose
      AND o.kind=sqlc.arg(source_kind)::text AND o.payload->>'message_id'=sqlc.arg(message_id)::uuid::text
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
SELECT r.id, COALESCE(peer.display_name,profile.display_name,'')::text AS name, purpose.options,
       preference.email, preference.push, COALESCE(viewer.first_name,'')::text AS first_name
FROM room r JOIN entity e ON e.id=r.id
JOIN entity parent ON parent.id=e.parent_id AND parent.entity_type='messaging'
JOIN attribute_type purpose ON purpose.kind='notification' AND purpose.name=sqlc.arg(purpose)::text
JOIN "user" viewer ON viewer.id=sqlc.arg(recipient)::uuid
LEFT JOIN notification_preference preference ON preference.user_id=viewer.id AND preference.purpose_id=purpose.id
LEFT JOIN profile ON profile.entity_id=r.id
LEFT JOIN profile peer ON peer.entity_id=CASE WHEN r.kind='direct' AND r.pair_key IS NOT NULL THEN
    CASE WHEN split_part(r.pair_key,':',1)=viewer.id::text THEN split_part(r.pair_key,':',2)::uuid
        ELSE split_part(r.pair_key,':',1)::uuid END END
WHERE r.kind::text=sqlc.arg(room_kind)::text
  AND EXISTS (SELECT FROM credential c WHERE c.resource_id=r.id AND c.actor_id=viewer.id
              AND c.role::text IN ('member','admin') AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp()))
  AND (SELECT v.allowed FROM authz_native_check(authz_subject_of(viewer.id,viewer.id),
       ARRAY[ROW(r.id,sqlc.arg(privilege)::authz_privilege)::authz_demand],false) v)
  -- A recipient's io.alkemio.muted room tag (specs/149-per-chat-mute/contracts/muted-room-tag.md).
  AND NOT EXISTS (SELECT FROM entity_actor_attribute muted
                  JOIN attribute_type tags ON tags.id=muted.attribute_type_id
                   AND tags.namespace='native' AND tags.kind='actor_state' AND tags.name='room_tags'
                  WHERE muted.entity_id=viewer.id AND muted.actor_id=viewer.id
                    AND muted.state_key=r.id::text AND muted.value->'tags' ? 'io.alkemio.muted')
ORDER BY r.id;
