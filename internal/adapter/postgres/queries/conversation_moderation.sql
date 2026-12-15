-- name: ConversationModerationRoom :one
SELECT (r.kind='direct')::boolean AS direct
FROM room r JOIN entity e ON e.id=r.id JOIN entity p ON p.id=e.parent_id
WHERE r.id=sqlc.arg(room_id)::uuid AND p.entity_type='messaging' AND r.kind IN ('direct','group');

-- name: ConversationInviteCandidate :one
SELECT public.actor_active(a.id)::boolean AS active,
       ((r.pair_key=conversation_pair(bound_actor(),a.id)) IS TRUE)::boolean AS direct_peer,
       EXISTS (SELECT FROM credential c WHERE c.resource_id=r.id AND c.actor_id=a.id
               AND (c.expires_at IS NULL OR c.expires_at>now())) AS already_joined,
       COALESCE((SELECT m.payload->>'membership'='ban' FROM message m JOIN attribute_type t ON t.id=m.kind_id
        WHERE m.scope_id=r.id AND m.state_key=a.id::text AND m.owner_actor_id IS NULL
          AND t.namespace='native' AND t.kind='message' AND t.name='member'
        ORDER BY m.origin_server_ts DESC LIMIT 1),false)::boolean AS banned,
       (SELECT count(DISTINCT c.actor_id) FROM credential c WHERE c.resource_id=r.id
        AND (c.expires_at IS NULL OR c.expires_at>now()))::bigint AS members
FROM room r
JOIN entity a ON a.id=sqlc.arg(target)::uuid
JOIN entity_type_config cfg ON cfg.entity_type=a.entity_type AND cfg.is_actor
WHERE r.id=sqlc.arg(room_id)::uuid;

-- name: GrantConversationRole :exec
WITH granted AS (
  INSERT INTO credential(actor_id,resource_id,role,issued_by)
  VALUES (sqlc.arg(target)::uuid,sqlc.arg(room_id)::uuid,
          sqlc.arg(role)::public.authz_relation::public.authz_credential_role,bound_actor())
  ON CONFLICT (actor_id,role,resource_id) DO UPDATE
  SET expires_at=NULL,issued_by=EXCLUDED.issued_by
  WHERE credential.expires_at<=now()
  RETURNING actor_id, actor_type
)
SELECT pg_notify('native_stream', CASE actor_type WHEN 'user' THEN actor_id::text ELSE '' END) FROM granted;

-- name: ConversationMembershipChanged :exec
UPDATE entity SET updated_at=now() WHERE id=sqlc.arg(room_id)::uuid;

-- name: RevokeConversationRole :execrows
DELETE FROM credential WHERE resource_id=sqlc.arg(room_id)::uuid AND actor_id=sqlc.arg(target)::uuid
  AND role::text=sqlc.arg(role)::public.authz_relation::text AND (expires_at IS NULL OR expires_at>now());

-- name: ConversationTargetCanGrant :one
SELECT EXISTS(
  SELECT FROM public.authz_holders(ARRAY[sqlc.arg(room_id)::uuid],
         ARRAY['GRANT']::public.authz_privilege[],ARRAY['held']::public.authz_subject_match[],ARRAY[sqlc.arg(target)::uuid])
)::boolean AS can_grant;

-- name: RenameGroupConversation :one
-- An empty name clears it. A profile row cannot exist without a name, so clearing removes the row, and only when
-- the row holds nothing else. held names what kept the row: 'avatar', 'topic' or 'other'; it is empty otherwise.
WITH cleared AS (
  DELETE FROM profile p WHERE p.entity_id=sqlc.arg(room_id)::uuid AND sqlc.arg(name)::text=''
    AND jsonb_strip_nulls(to_jsonb(p)-ARRAY['entity_id','display_name','updated_at'])='{}'::jsonb
  RETURNING p.entity_id
), renamed AS (
  INSERT INTO profile(entity_id,entity_type,display_name) SELECT sqlc.arg(room_id)::uuid,'room',sqlc.arg(name)::text WHERE sqlc.arg(name)::text<>''
  ON CONFLICT (entity_id) DO UPDATE SET display_name=EXCLUDED.display_name,updated_at=now()
  RETURNING entity_id
), touched AS (
  UPDATE entity SET updated_at=now() WHERE id IN (SELECT entity_id FROM renamed UNION ALL SELECT entity_id FROM cleared)
)
SELECT COALESCE((
  SELECT CASE WHEN p.avatar_file_id IS NOT NULL THEN 'avatar' WHEN p.tagline IS NOT NULL THEN 'topic' ELSE 'other' END
  FROM profile p WHERE p.entity_id=sqlc.arg(room_id)::uuid AND sqlc.arg(name)::text=''
    AND NOT EXISTS (SELECT FROM cleared)
),'')::text AS held;

-- name: NotifyConversationUpdate :exec
SELECT pg_notify(sqlc.arg(wake_channel)::text,sqlc.arg(room_id)::uuid::text);
