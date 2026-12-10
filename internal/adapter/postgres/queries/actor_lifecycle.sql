-- name: ReadActorLifecycleState :one
-- The declared source kind and modes are kept on the common parking declaration.
SELECT COALESCE(p.parked_from,e.entity_type)::public.authz_entity_type AS parked_from,
 COALESCE(p.mode,'')::text AS mode,
 COALESCE(c.options->'modes'->(COALESCE(p.parked_from,e.entity_type)::text) ? sqlc.arg(mode)::text,false)::boolean AS allows_mode
FROM entity e
CROSS JOIN entity_type_config c
LEFT JOIN parked_actor p ON p.id=e.id
WHERE e.id=sqlc.arg(actor)::uuid AND c.entity_type='parked_actor';

-- name: ReadActorLifecycleSource :one
SELECT e.handle,c.specialization_table,o.verified_by
FROM entity e JOIN entity_type_config c ON c.entity_type=e.entity_type
LEFT JOIN organization o ON o.id=e.id
WHERE e.id=sqlc.arg(actor)::uuid;

-- name: InsertParkedActor :exec
INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,reason,retained,verified_by)
VALUES(sqlc.arg(actor)::uuid,sqlc.arg(parked_from)::public.authz_entity_type,sqlc.arg(mode)::text,
 now(),sqlc.arg(parked_by)::uuid,sqlc.narg(reason)::text,sqlc.arg(retained)::jsonb,sqlc.narg(verified_by)::uuid);

-- name: ScrubKeptActor :execrows
UPDATE parked_actor SET mode='scrub',parked_by=sqlc.arg(parked_by)::uuid,parked_at=now(),retained='{}',verified_by=NULL
WHERE id=sqlc.arg(actor)::uuid AND mode='kept';

-- name: FlipActorToParked :execrows
UPDATE entity SET entity_type='parked_actor',handle=NULL,updated_at=now()
WHERE id=sqlc.arg(actor)::uuid AND entity_type=sqlc.arg(source_kind)::public.authz_entity_type;

-- name: ReadActorRestoreSnapshot :one
SELECT p.retained,p.verified_by,c.specialization_table
FROM parked_actor p JOIN entity_type_config c ON c.entity_type=p.parked_from
WHERE p.id=sqlc.arg(actor)::uuid AND p.mode='kept' AND p.parked_from=sqlc.arg(parked_from)::public.authz_entity_type;

-- name: FlipActorFromParked :execrows
UPDATE entity SET entity_type=sqlc.arg(parked_from)::public.authz_entity_type,handle=sqlc.narg(handle)::text,updated_at=now()
WHERE id=sqlc.arg(actor)::uuid AND entity_type='parked_actor';

-- name: DeleteParkedActor :exec
DELETE FROM parked_actor WHERE id=sqlc.arg(actor)::uuid;

-- name: ReadActorLifecycleIdentity :one
SELECT external_id FROM identity_binding
WHERE actor_id=sqlc.arg(actor)::uuid AND provider='kratos' AND state<>'deleted';

-- name: RetireScrubbedIdentity :exec
UPDATE identity_binding SET state='deleted',deleted_at=now(),provider_confirmed=false,credential_types=NULL,oidc_providers=NULL
WHERE actor_id=sqlc.arg(actor)::uuid AND state<>'deleted';

-- name: RevokeParkedActorSessions :exec
UPDATE identity_binding SET sessions_not_before=now()
WHERE actor_id=sqlc.arg(actor)::uuid;

-- name: DropPreParkingRows :exec
WITH facts AS (DELETE FROM entity_fact WHERE entity_id=sqlc.arg(actor)::uuid)
DELETE FROM credential WHERE actor_id=sqlc.arg(actor)::uuid AND resource_id<>sqlc.arg(actor)::uuid;

-- name: DropParkedActorRows :exec
WITH grants AS (DELETE FROM credential WHERE resource_id=sqlc.arg(actor)::uuid),
 keys AS (DELETE FROM api_key WHERE actor_id=sqlc.arg(actor)::uuid),
 labels AS (DELETE FROM label WHERE actor_id=sqlc.arg(actor)::uuid),
 push AS (UPDATE push_subscription SET status='disabled' WHERE user_id=sqlc.arg(actor)::uuid AND status='active')
DELETE FROM entity_actor_attribute a USING attribute_type t
WHERE t.id=a.attribute_type_id AND (a.entity_id=sqlc.arg(actor)::uuid OR a.actor_id=sqlc.arg(actor)::uuid)
  AND t.options#>'{parking,retain}' IS DISTINCT FROM 'true'::jsonb;

-- name: ReadRetainedParkingState :many
SELECT a.entity_id,a.actor_id,a.attribute_type_id,a.state_key,a.value,(t.options#>'{parking,patch}')::jsonb AS patch
FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE (a.entity_id=sqlc.arg(actor)::uuid OR a.actor_id=sqlc.arg(actor)::uuid)
  AND t.options#>'{parking,retain}'='true'::jsonb;

-- name: UpdateRetainedParkingState :execrows
UPDATE entity_actor_attribute SET value=sqlc.arg(value)::jsonb,updated_at=now()
WHERE entity_id=sqlc.arg(entity_id)::uuid AND actor_id=sqlc.arg(actor_id)::uuid
  AND attribute_type_id=sqlc.arg(attribute_type_id)::uuid AND state_key=sqlc.arg(state_key)::text
  AND value=sqlc.arg(previous)::jsonb;

-- name: ReadScrubbedActorAddress :one
SELECT COALESCE(u.email,o.contact_email,p.retained->>'email',p.retained->>'contact_email','')::text
FROM entity e LEFT JOIN "user" u ON u.id=e.id LEFT JOIN organization o ON o.id=e.id
LEFT JOIN parked_actor p ON p.id=e.id WHERE e.id=sqlc.arg(actor)::uuid;

-- name: ScrubParkedActorProfile :exec
UPDATE profile f SET display_name=c.options->'face'->>p.parked_from::text,
 tagline=NULL,description=NULL,location=NULL,avatar_file_id=NULL,avatar_alt=NULL,
 banner_file_id=NULL,banner_alt=NULL,banner_wide_file_id=NULL,banner_wide_alt=NULL,
 card_file_id=NULL,card_alt=NULL,updated_at=now()
FROM parked_actor p JOIN entity_type_config c ON c.entity_type='parked_actor'
WHERE f.entity_id=p.id AND p.id=sqlc.arg(actor)::uuid;

-- name: EraseActorProfileAttachments :exec
-- After the profile slots are cleared, the actor's links, gallery items and file rows go with their WOPI tokens; the bytes
-- stay. A file is used only by rows of its owner (ReleaseOwnerFile),
-- and an actor owns no document, room or attestation subject, so these are all the uses.
WITH links AS (DELETE FROM link WHERE owner_entity_id=sqlc.arg(actor)::uuid),
 gallery AS (DELETE FROM gallery_item WHERE owner_entity_id=sqlc.arg(actor)::uuid),
 owned AS (DELETE FROM file WHERE owner_entity_id=sqlc.arg(actor)::uuid RETURNING id),
 released AS MATERIALIZED (SELECT array_agg(id ORDER BY id) AS ids FROM owned)
DELETE FROM access_tokens t USING released r -- on the released key interval, as DetachFileReferences
WHERE t.file_id BETWEEN r.ids[1] AND r.ids[cardinality(r.ids)] AND t.file_id=ANY(r.ids);

-- name: EraseActorProfileAttributes :exec
WITH scoped AS (DELETE FROM entity_attribute WHERE entity_id=sqlc.arg(actor)::uuid),
 labels AS (DELETE FROM label WHERE entity_id=sqlc.arg(actor)::uuid)
DELETE FROM choice_set WHERE owner_entity_id=sqlc.arg(actor)::uuid;

-- name: DropScrubbedActorPush :exec
DELETE FROM push_subscription WHERE user_id=sqlc.arg(actor)::uuid;

-- name: DropAnonymousInvitationAddress :exec
DELETE FROM membership_request WHERE actor_id IS NULL AND email=sqlc.arg(address)::text;

-- name: ClearActorInvitationDetails :exec
UPDATE membership_request SET email=NULL,answers=NULL,message=NULL
WHERE actor_id=sqlc.arg(actor)::uuid;

-- name: ReadActorMessageBodies :many
SELECT m.id,(m.payload->'refs')::jsonb AS refs,m.payload
FROM message m JOIN attribute_type k ON k.id=m.kind_id
WHERE m.sender_id=sqlc.arg(actor)::uuid AND k.options->>'channel'='timeline'
  AND m.payload-ARRAY['refs']<>'{}';

-- name: PermitActorMessageScrub :exec
SELECT set_config('app.message_scrub_actor',sqlc.arg(actor)::uuid::text,true);

-- name: ScrubActorMessageBody :execrows
UPDATE message SET payload=sqlc.arg(scrubbed)::jsonb,media_file_id=NULL,media_locator_id=NULL
WHERE id=sqlc.arg(id)::uuid AND payload=sqlc.arg(previous)::jsonb;

-- name: RemoveFrozenActorFacts :exec
WITH events AS (
 UPDATE outbox SET payload=payload #- ARRAY['actor_facts',sqlc.arg(actor)::uuid::text]
 WHERE payload#>'{refs,actors}' @> sqlc.arg(refs)::jsonb
), feed AS (
 UPDATE activity SET payload=payload #- ARRAY['actor_facts',sqlc.arg(actor)::uuid::text]
 WHERE payload#>'{refs,actors}' @> sqlc.arg(refs)::jsonb
), own_inbox AS (
 DELETE FROM notification WHERE recipient_id=sqlc.arg(actor)::uuid
), other_inbox AS (
 UPDATE notification SET payload=payload #- ARRAY['actor_facts',sqlc.arg(actor)::uuid::text]
 WHERE recipient_id<>sqlc.arg(actor)::uuid AND payload#>'{refs,actors}' @> sqlc.arg(refs)::jsonb
)
UPDATE notification_delivery SET state='suppressed',payload=NULL,destination=NULL,outcome='actor_erased',updated_at=now()
WHERE recipient_id=sqlc.arg(actor)::uuid OR payload#>'{refs,actors}' @> sqlc.arg(refs)::jsonb;

-- name: ReadActorScrubAuditEntries :many
SELECT a.id,a.payload,ARRAY(
 SELECT jsonb_array_elements_text(c.options->'audit_categories'->a.category->'pii_keys')
)::text[] AS pii_keys
FROM audit_entry a CROSS JOIN entity_type_config c
WHERE c.entity_type='platform' AND (a.subject_id=sqlc.arg(actor)::uuid OR a.initiator_id=sqlc.arg(actor)::uuid)
  AND jsonb_typeof(c.options->'audit_categories'->a.category->'pii_keys')='array';

-- name: ScrubActorAuditEntry :execrows
UPDATE audit_entry SET payload=sqlc.arg(scrubbed)::jsonb
WHERE id=sqlc.arg(id)::uuid AND payload=sqlc.arg(previous)::jsonb;

-- name: CurrentActorLifecycleIntent :one
SELECT COALESCE((
 SELECT id=sqlc.arg(audit_id)::uuid FROM audit_entry
 WHERE subject_id=sqlc.arg(actor)::uuid AND category IN ('actor_parked','actor_restored')
   AND action=category AND correlation_id IS NULL AND outcome IN ('requested','completed')
 ORDER BY recorded_tx DESC,id DESC LIMIT 1
),false)::boolean AS current;

-- name: ReadCaptureLifecycleProof :one
SELECT (c.options->'proof_pairs')::jsonb AS pairs,
 COALESCE((
   SELECT CASE WHEN a.outcome='requested' AND NOT EXISTS(
     SELECT FROM audit_entry outcome WHERE outcome.correlation_id=a.id AND outcome.outcome='completed'
       AND outcome.category=a.category AND outcome.action=a.action
   ) THEN a.action END
   FROM audit_entry a WHERE a.subject_id=b.actor_id AND a.category IN ('actor_parked','actor_restored')
     AND a.action=a.category AND a.correlation_id IS NULL AND a.payload#>>'{proof,source}'='intent'
   ORDER BY a.recorded_tx DESC,a.id DESC LIMIT 1
 ),'')::text AS pending
FROM identity_binding b
JOIN entity e ON e.id=b.actor_id
JOIN entity_type_config c ON c.entity_type='parked_actor'
LEFT JOIN parked_actor p ON p.id=e.id
WHERE b.provider='kratos' AND b.actor_id=sqlc.arg(actor)::uuid
 AND b.external_id=sqlc.arg(external)::uuid::text AND b.state=sqlc.arg(binding_state)::text
 AND e.entity_type=sqlc.arg(entity_type)::public.authz_entity_type
 AND COALESCE(p.mode,'')=sqlc.arg(mode)::text;
