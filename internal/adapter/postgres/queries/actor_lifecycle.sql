-- name: ReadActorLifecycleState :one
-- The declared source kind and modes are kept on the common parking declaration.
SELECT COALESCE(p.parked_from,e.entity_type)::public.authz_entity_type AS parked_from,
 COALESCE(p.mode,'')::text AS mode,
 -- A parked actor whose mode its kind no longer declares (an organization parked kept before it lost that mode) changes
 -- mode no more; restore does not read this.
 COALESCE(c.options->'modes'->(COALESCE(p.parked_from,e.entity_type)::text) ? sqlc.arg(mode)::text
  AND (p.mode IS NULL OR c.options->'modes'->(p.parked_from::text) ? p.mode),false)::boolean AS allows_mode,
 COALESCE(c.options->'authority'->COALESCE(p.parked_from,e.entity_type)::text->>'admin','')::text AS admin_privilege,
 COALESCE(parent.entity_type='parked_actor',false)::boolean AS parked_parent,
 live.id AS live_account, COALESCE(paired.id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS paired_account
FROM entity e
CROSS JOIN entity_type_config c
LEFT JOIN parked_actor p ON p.id=e.id
JOIN entity parent ON parent.id=e.parent_id
LEFT JOIN entity live ON live.parent_id=e.id AND live.entity_type='account'
LEFT JOIN LATERAL (
 SELECT a.id FROM entity child JOIN parked_actor a ON a.id=child.id
 WHERE child.parent_id=e.id AND child.entity_type='parked_actor'
  AND a.parked_from='account' AND a.mode='kept' AND a.reason='owner_park'
 LIMIT 1
) paired ON p.mode='kept'
WHERE e.id=sqlc.arg(actor)::uuid AND c.entity_type='parked_actor';

-- name: ReadActorLifecycleSource :one
SELECT c.specialization_table,o.verified_by
FROM entity e JOIN entity_type_config c ON c.entity_type=e.entity_type
LEFT JOIN organization o ON o.id=e.id
WHERE e.id=sqlc.arg(actor)::uuid;

-- name: InsertParkedActor :exec
INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,reason,retained,verified_by)
SELECT actor,sqlc.arg(parked_from)::public.authz_entity_type,sqlc.arg(mode)::text,
 now(),sqlc.arg(parked_by)::uuid,sqlc.narg(reason)::text,snapshot,sqlc.narg(verified_by)::uuid
FROM ROWS FROM(unnest(sqlc.arg(actors)::uuid[]),unnest(sqlc.arg(retained)::jsonb[])) rows(actor,snapshot);

-- name: ScrubKeptActor :execrows
WITH changed AS (
 UPDATE parked_actor SET mode='scrub',parked_by=sqlc.arg(parked_by)::uuid,parked_at=now(),retained='{}',verified_by=NULL
 WHERE id=sqlc.arg(actor)::uuid AND mode='kept' RETURNING id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);

-- name: FlipActorToParked :execrows
UPDATE entity SET entity_type='parked_actor',handle=NULL,updated_at=now()
WHERE id=ANY(sqlc.arg(actors)::uuid[]) AND entity_type=sqlc.arg(source_kind)::public.authz_entity_type;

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

-- name: ReadPendingParkedIdentityDeletion :one
-- A kept park retires the binding before its provider command runs. On a scrub
-- upgrade, carry the provider ID of that intent if it still needs completion. The
-- retired binding is the authority, not the command, which expires with its kind's
-- lifetime; the park wrote both in one transaction, so both carry its now().
WITH latest AS (
 SELECT id,category,outcome,payload,created_at FROM audit_entry
 WHERE subject_id=sqlc.arg(actor)::uuid AND category IN ('actor_parked','actor_restored')
   AND action=category AND correlation_id IS NULL AND outcome IN ('requested','completed')
 ORDER BY recorded_tx DESC,id DESC LIMIT 1
)
SELECT b.external_id
FROM latest a JOIN identity_binding b ON b.actor_id=sqlc.arg(actor)::uuid AND b.provider='kratos'
 AND b.state='deleted' AND b.deleted_at=a.created_at
WHERE a.category='actor_parked' AND a.outcome='requested' AND a.payload->>'mode'='kept'
 AND NOT EXISTS (
  SELECT FROM audit_entry completed
  WHERE completed.subject_id=sqlc.arg(actor)::uuid AND completed.category=a.category
   AND completed.action=a.category AND completed.correlation_id=a.id AND completed.outcome='completed'
 );

-- name: RetireParkedIdentity :exec
UPDATE identity_binding SET state='deleted',deleted_at=now(),provider_confirmed=false,credential_types=NULL,oidc_providers=NULL
WHERE actor_id=sqlc.arg(actor)::uuid AND state<>'deleted';

-- name: RevokeParkedActorSessions :exec
UPDATE identity_binding SET sessions_not_before=now()
WHERE actor_id=sqlc.arg(actor)::uuid;

-- name: DropPreParkingRows :exec
-- The actors' organisation admin notices go with their credentials: nothing would let them read those again (#24).
WITH facts AS (DELETE FROM entity_fact WHERE entity_id=ANY(sqlc.arg(actors)::uuid[])),
 notices AS (DELETE FROM notification n WHERE n.recipient_id=ANY(sqlc.arg(actors)::uuid[])
  AND n.type_id=ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.kind='notification' AND t.options->>'source_privilege'='GRANT')))
DELETE FROM credential WHERE actor_id=ANY(sqlc.arg(actors)::uuid[]) AND resource_id<>ALL(sqlc.arg(actors)::uuid[]);

-- name: DropParkedActorRows :exec
-- A parked organisation's admin notices go with the credentials held on it (#24).
WITH grants AS (DELETE FROM credential WHERE resource_id=ANY(sqlc.arg(actors)::uuid[]) RETURNING actor_id,resource_id),
 notices AS (DELETE FROM notification n WHERE n.recipient_id=ANY(ARRAY(SELECT actor_id FROM grants))
  AND n.type_id=ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.kind='notification' AND t.options->>'source_privilege'='GRANT'))
  AND EXISTS(SELECT FROM grants g WHERE g.actor_id=n.recipient_id AND n.payload#>'{refs,organizations}' ? g.resource_id::text)),
 keys AS (DELETE FROM api_key WHERE actor_id=ANY(sqlc.arg(actors)::uuid[])),
 labels AS (DELETE FROM label WHERE actor_id=ANY(sqlc.arg(actors)::uuid[])),
 push AS (UPDATE push_subscription SET status='disabled' WHERE user_id=ANY(sqlc.arg(actors)::uuid[]) AND status='active')
DELETE FROM entity_actor_attribute a USING attribute_type t
WHERE t.id=a.attribute_type_id AND (a.entity_id=ANY(sqlc.arg(actors)::uuid[]) OR a.actor_id=ANY(sqlc.arg(actors)::uuid[]))
  AND t.options#>'{parking,retain}' IS DISTINCT FROM 'true'::jsonb;

-- name: ReadRetainedParkingState :many
SELECT a.entity_id,a.actor_id,a.attribute_type_id,a.state_key,a.value,(t.options#>'{parking,patch}')::jsonb AS patch
FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE (a.entity_id=sqlc.arg(actor)::uuid OR a.actor_id=sqlc.arg(actor)::uuid)
  AND t.options#>'{parking,retain}'='true'::jsonb;

-- name: UpdateRetainedParkingState :execrows
UPDATE entity_actor_attribute a SET value=p.value,updated_at=now()
FROM ROWS FROM(unnest(sqlc.arg(entities)::uuid[]),unnest(sqlc.arg(actors)::uuid[]),unnest(sqlc.arg(types)::uuid[]),
 unnest(sqlc.arg(keys)::text[]),unnest(sqlc.arg(values)::jsonb[]),unnest(sqlc.arg(previous)::jsonb[])) p(entity_id,actor_id,attribute_type_id,state_key,value,previous)
WHERE (a.entity_id,a.actor_id,a.attribute_type_id,a.state_key,a.value)=(p.entity_id,p.actor_id,p.attribute_type_id,p.state_key,p.previous);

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
WHERE f.entity_id=p.id AND p.id=ANY(sqlc.arg(actors)::uuid[]);

-- name: EraseActorProfileAttachments :exec
-- After the profile slots are cleared, the actors' links, gallery items and file rows go with their WOPI tokens; the bytes
-- stay. A file is used only by rows of its owner (ReleaseOwnerFile),
-- and an actor owns no document, room or attestation subject, so these are all the uses.
WITH links AS (DELETE FROM link WHERE owner_entity_id=ANY(sqlc.arg(actors)::uuid[])),
 gallery AS (DELETE FROM gallery_item WHERE owner_entity_id=ANY(sqlc.arg(actors)::uuid[])),
 owned AS (DELETE FROM file WHERE owner_entity_id=ANY(sqlc.arg(actors)::uuid[]) RETURNING id),
 released AS MATERIALIZED (SELECT array_agg(id ORDER BY id) AS ids FROM owned)
DELETE FROM access_tokens t USING released r -- on the released key interval, as DetachFileReferences
WHERE t.file_id BETWEEN r.ids[1] AND r.ids[cardinality(r.ids)] AND t.file_id=ANY(r.ids);

-- name: EraseActorProfileAttributes :exec
WITH plans AS (
 DELETE FROM plan_assignment p USING parked_actor a
 WHERE p.target_entity_id=a.id AND a.id=ANY(sqlc.arg(actors)::uuid[]) AND a.parked_from='account'
), scoped AS (DELETE FROM entity_attribute WHERE entity_id=ANY(sqlc.arg(actors)::uuid[])),
 labels AS (DELETE FROM label WHERE entity_id=ANY(sqlc.arg(actors)::uuid[]))
DELETE FROM choice_set WHERE owner_entity_id=ANY(sqlc.arg(actors)::uuid[]);

-- name: DropScrubbedActorPush :exec
DELETE FROM push_subscription WHERE user_id=ANY(sqlc.arg(actors)::uuid[]);

-- name: DropAnonymousInvitationAddress :exec
DELETE FROM membership_request WHERE actor_id IS NULL AND email=sqlc.arg(address)::text;

-- name: ClearActorInvitationDetails :exec
UPDATE membership_request SET email=NULL,answers=NULL,message=NULL
WHERE actor_id=ANY(sqlc.arg(actors)::uuid[]);

-- name: ReadActorMessageBodies :many
SELECT m.id,m.xmin::text AS version,(m.payload->'refs')::jsonb AS refs
FROM message m JOIN attribute_type k ON k.id=m.kind_id
WHERE m.sender_id=ANY(sqlc.arg(actors)::uuid[]) AND k.options->>'channel'='timeline'
  AND m.payload @? '$.keyvalue() ? (@.key != "refs")';

-- name: ScrubActorMessageBody :execrows
-- The row's SET list names its sender for the message guard before the guard trigger reads it.
UPDATE message m SET
 payload=CASE WHEN current_setting('app.message_scrub_actor',true)=m.sender_id::text THEN p.scrubbed
  WHEN set_config('app.message_scrub_actor',m.sender_id::text,true) IS NOT NULL THEN p.scrubbed ELSE m.payload END,
 media_file_id=NULL,media_locator_id=NULL
FROM ROWS FROM(unnest(sqlc.arg(ids)::uuid[]),unnest(sqlc.arg(versions)::text[]),unnest(sqlc.arg(scrubbed)::jsonb[])) p(id,version,scrubbed)
WHERE m.id=p.id AND m.sender_id=ANY(sqlc.arg(actors)::uuid[]) AND m.xmin=p.version::xid;

-- name: DropErasedActorNotifications :exec
WITH own_inbox AS (
 DELETE FROM notification WHERE recipient_id=ANY(sqlc.arg(actors)::uuid[])
)
UPDATE notification_delivery SET state='suppressed',payload=NULL,destination=NULL,outcome='actor_erased',updated_at=now()
WHERE recipient_id=ANY(sqlc.arg(actors)::uuid[]) OR payload#>'{refs,actors}' @> ANY(sqlc.arg(refs)::jsonb[]);

-- name: FrozenActorFactPayloads :many
-- The frozen event, feed and other recipients' inbox payloads that still carry an erased actor's facts, by row key.
SELECT 'outbox'::text AS source,o.created_at,o.id AS row_id,'00000000-0000-0000-0000-000000000000'::uuid AS id,o.payload
FROM outbox o
WHERE o.payload#>'{refs,actors}' @> ANY(sqlc.arg(refs)::jsonb[]) AND (o.payload->'actor_facts') ?| sqlc.arg(keys)::text[]
UNION ALL
SELECT 'activity',a.created_at,a.row_id,'00000000-0000-0000-0000-000000000000'::uuid,a.payload FROM activity a
WHERE a.payload#>'{refs,actors}' @> ANY(sqlc.arg(refs)::jsonb[]) AND (a.payload->'actor_facts') ?| sqlc.arg(keys)::text[]
UNION ALL
SELECT 'notification',n.created_at,0,n.id,n.payload FROM notification n
WHERE n.recipient_id<>ALL(sqlc.arg(actors)::uuid[]) AND n.payload#>'{refs,actors}' @> ANY(sqlc.arg(refs)::jsonb[])
 AND (n.payload->'actor_facts') ?| sqlc.arg(keys)::text[]
ORDER BY 1,2,3,4;

-- name: RemoveFrozenActorFacts :many
-- Each payload finds its values by its row's position among its table's rows, and is replaced only over the value read
-- (FrozenActorFactPayloads); the trigger admits actor-fact removal only.
WITH events AS (
 UPDATE outbox o SET payload=(sqlc.arg(outbox_next)::jsonb[])[array_position(sqlc.arg(outbox_ids)::bigint[],o.id)]
 WHERE o.id=ANY(sqlc.arg(outbox_ids)::bigint[])
   AND o.payload=(sqlc.arg(outbox_observed)::jsonb[])[array_position(sqlc.arg(outbox_ids)::bigint[],o.id)]
 RETURNING 'outbox'::text AS source,o.created_at,o.id AS row_id,'00000000-0000-0000-0000-000000000000'::uuid AS id
), feed AS (
 UPDATE activity a SET payload=(sqlc.arg(feed_next)::jsonb[])[array_position(sqlc.arg(feed_rows)::bigint[],a.row_id)]
 WHERE a.created_at=ANY(sqlc.arg(feed_created)::timestamptz[]) AND a.row_id=ANY(sqlc.arg(feed_rows)::bigint[])
   AND a.payload=(sqlc.arg(feed_observed)::jsonb[])[array_position(sqlc.arg(feed_rows)::bigint[],a.row_id)]
 RETURNING 'activity'::text AS source,a.created_at,a.row_id,'00000000-0000-0000-0000-000000000000'::uuid AS id
), inbox AS (
 UPDATE notification n SET payload=(sqlc.arg(inbox_next)::jsonb[])[array_position(sqlc.arg(inbox_ids)::uuid[],n.id)]
 WHERE n.created_at=ANY(sqlc.arg(inbox_created)::timestamptz[]) AND n.id=ANY(sqlc.arg(inbox_ids)::uuid[])
   AND n.payload=(sqlc.arg(inbox_observed)::jsonb[])[array_position(sqlc.arg(inbox_ids)::uuid[],n.id)]
 RETURNING 'notification'::text AS source,n.created_at,0::bigint AS row_id,n.id
)
SELECT * FROM events UNION ALL SELECT * FROM feed UNION ALL SELECT * FROM inbox;

-- name: ReadActorScrubAuditEntries :many
WITH addressed AS MATERIALIZED (
 SELECT id,category,payload FROM audit_entry WHERE subject_id=ANY(sqlc.arg(actors)::uuid[])
 UNION ALL
 SELECT id,category,payload FROM audit_entry WHERE initiator_id=ANY(sqlc.arg(actors)::uuid[])
 AND (subject_id IS NULL OR subject_id<>ALL(sqlc.arg(actors)::uuid[]))
)
SELECT a.id,a.payload,ARRAY(
 SELECT jsonb_array_elements_text(c.options->'audit_categories'->a.category->'pii_keys')
)::text[] AS pii_keys
FROM addressed a CROSS JOIN entity_type_config c
WHERE c.entity_type='platform' AND jsonb_typeof(c.options->'audit_categories'->a.category->'pii_keys')='array';

-- name: ScrubActorAuditEntry :execrows
UPDATE audit_entry a SET payload=p.scrubbed
FROM ROWS FROM(unnest(sqlc.arg(ids)::uuid[]),unnest(sqlc.arg(previous)::jsonb[]),unnest(sqlc.arg(scrubbed)::jsonb[])) p(id,previous,scrubbed)
WHERE a.id=p.id AND a.payload=p.previous;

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

-- name: FinishParkingRequests :many
-- Invitations and applications leave their actionable states by the declared transitions, with the fact and timestamps:
-- the parked actors' own and those whose resource (the request's parent) is a parked actor (legacy
-- role.set.service.ts:255-273, from organization.service.ts:409). An invitation addressed to a parked organization or virtual
-- contributor lets that account's admins read its space while it is open (the invitation_account path), so it is flagged
-- with its space.
WITH action AS MATERIALIZED (
 SELECT r.id,r.machine,r.state,CASE
  WHEN sqlc.arg(archive)::boolean THEN 'ARCHIVE'
  WHEN r.kind='membership_application' THEN 'REJECT'
  ELSE 'CANCEL' END AS event
 FROM membership_request r
 WHERE r.id=ANY(ARRAY(SELECT id FROM membership_request WHERE actor_id=ANY(sqlc.arg(actors)::uuid[])
   UNION SELECT id FROM entity WHERE parent_id=ANY(sqlc.arg(actors)::uuid[]) AND entity_type='membership_request'))
  AND (NOT sqlc.arg(archive)::boolean OR r.kind='membership_application')
), steps AS MATERIALIZED (
 SELECT a.id,a.state,a.event,t.to_state
 FROM action a
 JOIN LATERAL (
  SELECT to_state FROM lifecycle_transition
  WHERE kind=a.machine AND from_state=a.state AND event=a.event
  OFFSET 0
 ) t ON true
), requests AS (
 UPDATE membership_request r SET state=s.to_state,
  decided_by=CASE WHEN s.event='ARCHIVE' THEN r.decided_by ELSE sqlc.arg(contributor)::uuid END, -- archiving keeps the earlier decision
  decided_at=CASE WHEN s.event='ARCHIVE' THEN r.decided_at ELSE now() END
 FROM steps s WHERE r.id=s.id AND r.state=s.state
 RETURNING r.id,r.state,r.kind,r.actor_id
), facts AS (
 UPDATE entity_fact f SET value=ROW('string',NULL,NULL,r.state)::public.authz_scalar
 FROM requests r WHERE f.entity_id=r.id AND f.fact_id='lifecycle_state'
)
UPDATE entity e SET updated_at=now() FROM requests r LEFT JOIN parked_actor addressee ON addressee.id=r.actor_id
WHERE e.id=r.id
RETURNING e.parent_id::uuid AS resource,
 COALESCE(r.kind='membership_invitation' AND addressee.parked_from IN ('organization','virtual_contributor'),false)::boolean AS account_invitation;

-- name: ReadVCParkingState :many
SELECT e.id,g.ai_persona_id,p.retained,k.id AS knowledge_root
FROM unnest(sqlc.arg(actors)::uuid[]) ids(id)
JOIN entity e ON e.id=ids.id
LEFT JOIN agent g ON g.id=e.id
LEFT JOIN parked_actor p ON p.id=e.id AND p.mode='kept' AND p.parked_from='virtual_contributor'
LEFT JOIN entity k ON k.parent_id=e.id AND k.entity_type='knowledge_base'
WHERE (g.entity_type='virtual_contributor'
 AND (sqlc.narg(expected_source)::uuid IS NULL OR (g.knowledge_kind='space' AND g.knowledge_entity_id=sqlc.narg(expected_source))))
 OR (sqlc.arg(kept)::boolean AND p.id IS NOT NULL);

-- name: DeleteParkedVCAgents :execrows
DELETE FROM agent WHERE id=ANY(sqlc.arg(actors)::uuid[]) AND entity_type='virtual_contributor'
 AND (sqlc.narg(expected_source)::uuid IS NULL OR (knowledge_kind='space' AND knowledge_entity_id=sqlc.narg(expected_source)));

-- name: DeleteParkedVCPersonas :exec
DELETE FROM entity WHERE id=ANY(sqlc.arg(personas)::uuid[]) AND entity_type='ai_persona';

-- name: VCParkingHolderBlocked :one
WITH departing AS (
 SELECT c.resource_id,c.role,ROW(c.resource_id,c.role,ROW('exact',c.actor_type)::public.authz_actor_selector)::public.authz_credential_role_key AS demand
 FROM credential c JOIN delete_blocker_kind k ON k.kind='LAST_HOLDER' AND c.resource_type=ANY(k.resource_kinds)
 WHERE c.actor_id=ANY(sqlc.arg(actors)::uuid[]) AND (c.expires_at IS NULL OR c.expires_at>now()) AND actor_active(c.actor_id)
)
SELECT EXISTS (
 SELECT FROM authz_credential_role_selection(ARRAY(SELECT DISTINCT demand FROM departing),false) AS p(demand,policy,admits)
 WHERE (p.policy).min_holders IS NOT NULL AND NOT EXISTS (
  SELECT FROM credential c WHERE c.resource_id=(p.demand).resource AND c.role::text=(p.demand).role::text
   AND c.actor_id<>ALL(sqlc.arg(actors)::uuid[]) AND (c.expires_at IS NULL OR c.expires_at>now()) AND actor_active(c.actor_id)
 )
)::boolean AS blocked;


-- name: AppendParkingAudit :exec
INSERT INTO audit_entry(category,action,subject_id,initiator_id,effective_actor_id,initiator_role,outcome,payload)
SELECT sqlc.arg(category),sqlc.arg(action),actor,sqlc.arg(initiator)::uuid,sqlc.arg(effective)::uuid,
 sqlc.narg(role)::text,sqlc.arg(outcome)::text,sqlc.arg(payload)::jsonb
FROM unnest(sqlc.arg(actors)::uuid[]) ids(actor);
