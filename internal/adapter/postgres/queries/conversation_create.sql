-- name: CheckConversationCreation :one
WITH messaging AS (
  SELECT id FROM entity WHERE entity_type = 'messaging' AND parent_id = platform_id()
), candidates AS MATERIALIZED (
  SELECT candidate.id,entity.entity_type
  FROM unnest(sqlc.arg(invitees)::uuid[]) candidate(id)
  CROSS JOIN LATERAL (SELECT entity_type FROM entity WHERE id=candidate.id OFFSET 0) entity
), actor_types AS MATERIALIZED (
  SELECT entity_type FROM entity_type_config
  WHERE is_actor AND entity_type=ANY(ARRAY(SELECT DISTINCT entity_type FROM candidates))
), participants AS (
  SELECT id FROM candidates JOIN actor_types USING (entity_type)
), verdicts AS (
  SELECT verdict.target::uuid, verdict.privilege::public.authz_privilege, verdict.allowed::boolean
  FROM public.authz_evaluate(ARRAY(
    SELECT ROW(id, 'CREATE'::public.authz_privilege)::public.authz_demand FROM messaging
    UNION ALL
    SELECT ROW(id, 'CREATE_MESSAGE'::public.authz_privilege)::public.authz_demand FROM participants
  ), false) AS verdict(target, privilege, allowed, proofs)
)
SELECT messaging.id AS parent_id,
       ((SELECT count(*) FROM participants) = cardinality(sqlc.arg(invitees)::uuid[])
         AND EXISTS (SELECT 1 FROM verdicts WHERE privilege = 'CREATE' AND allowed))::boolean AS allowed,
       ARRAY(SELECT target FROM verdicts WHERE privilege = 'CREATE_MESSAGE' AND allowed ORDER BY target)::uuid[] AS invitees
FROM messaging;

-- name: FindDirectConversation :one
SELECT r.id, EXISTS (
  SELECT FROM credential c WHERE c.resource_id = r.id AND c.actor_id = bound_actor()
    AND (c.expires_at IS NULL OR c.expires_at > now())
)::boolean AS joined
FROM room r JOIN entity e ON e.id = r.id
WHERE r.kind = 'direct' AND e.parent_id = sqlc.arg(parent)::uuid
  AND r.pair_key = conversation_pair(bound_actor(), sqlc.arg(invitee)::uuid);

-- name: InsertConversationRoom :exec
SELECT create_entity_with_profile('room',sqlc.arg(parent)::uuid,NULL,sqlc.narg(display_name)::text,
 sqlc.narg(tagline)::text,p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(room)::uuid,
 p_detail=>jsonb_build_object(
  'kind',CASE WHEN sqlc.arg(direct)::boolean THEN 'direct' ELSE 'group' END,
  'pair_key',CASE WHEN sqlc.arg(direct)::boolean THEN conversation_pair(bound_actor(), sqlc.arg(first_invitee)::uuid) END
 ));

-- name: GrantConversationParticipants :one
WITH granted AS (
  INSERT INTO credential(actor_id, resource_id, role, issued_by)
  SELECT actor, sqlc.arg(room)::uuid,
         CASE WHEN sqlc.arg(direct)::boolean OR actor = bound_actor()
           THEN 'admin'::public.authz_credential_role ELSE 'member'::public.authz_credential_role END,
         sqlc.arg(issuer)::uuid
  FROM unnest(ARRAY[bound_actor()] || sqlc.arg(invitees)::uuid[]) AS actor
  ON CONFLICT (actor_id, role, resource_id) DO NOTHING
  RETURNING actor_id
), notified AS MATERIALIZED (
  -- A conversation joins a sync only through the reader's own credential, so each participant's own syncs wake.
  SELECT pg_notify(sqlc.arg(wake_channel)::text, 'access:'||actor_id::text) FROM granted
)
SELECT (SELECT count(*) FROM granted)::bigint AS granted FROM (SELECT count(*) FROM notified) wake;
