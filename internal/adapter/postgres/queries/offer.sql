-- name: OfferAdmission :one
WITH offered_role AS (
 SELECT e.id,min(r.grant_privilege::text)::text AS privilege,e.entity_type::text AS target_type,
  COALESCE(bool_and((r.actor_type).entity_type IS NOT DISTINCT FROM 'guest'),false)::boolean AS guest_only,
  COALESCE(max(r.requires_entry_role::text),'')::text AS entry_role -- the entry role the offered role requires, as declared on its rows
 FROM entity e JOIN entity p ON p.id=e.parent_id
 JOIN credential_allowed_role r ON r.resource_type=e.entity_type AND r.resource_id IS NULL
 WHERE e.id=sqlc.arg(target)::uuid AND r.role::text=sqlc.arg(role)::text AND 'invite'=ANY(r.entry_modes)
  AND (r.parent_types IS NULL OR p.entity_type=ANY(r.parent_types))
  AND NOT (r.blocked_settings && ARRAY['document_draft']::authz_content_marker[]
   AND EXISTS(SELECT FROM document d WHERE d.id=e.id AND d.draft_expires_at IS NOT NULL))
 GROUP BY e.id
 HAVING count(DISTINCT r.grant_privilege)=1
)
SELECT offered_role.privilege,offered_role.target_type,offered_role.guest_only,offered_role.entry_role
FROM offered_role
WHERE NOT guest_only OR COALESCE((
 SELECT (f.value).boolean_value FROM entity_ancestors(offered_role.id) a
 JOIN entity_fact f ON f.entity_id=a.id AND f.fact_id='allow_guests'
 ORDER BY a.depth LIMIT 1
),false);

-- name: InsertOffer :exec
WITH spine AS (
 SELECT create_entity_with_profile('membership_request',sqlc.arg(target)::uuid,NULL,NULL,
   p_created_by=>sqlc.arg(issuer)::uuid,p_id=>sqlc.arg(id)::uuid,p_created_at=>sqlc.arg(created_at)::timestamptz) AS id
), request AS (
 INSERT INTO membership_request(id,kind,state,machine,roles,token_hash,expires_at,use_limit)
 SELECT id,'membership_offer','open','membership_request:offer',
  ARRAY[sqlc.arg(role)::text::authz_credential_role],sqlc.arg(secret_hash)::bytea,
  sqlc.narg(deadline)::timestamptz,sqlc.narg(uses)::integer FROM spine RETURNING id
)
INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT id,'membership_request','lifecycle_state','membership_request:offer',ROW('string',NULL,NULL,'open')::authz_scalar
 FROM request;

-- name: FindOffer :one
SELECT r.id,e.parent_id AS target,e.created_by AS issuer,r.roles[1]::text AS role,r.expires_at
FROM membership_request r JOIN entity e ON e.id=r.id
WHERE r.kind='membership_offer' AND r.state='open' AND cardinality(r.roles)=1 AND e.created_by IS NOT NULL
 AND (r.expires_at IS NULL OR r.expires_at>statement_timestamp())
 AND (r.token_hash=sqlc.narg(secret_hash)::bytea OR (
   e.parent_id=sqlc.narg(whiteboard)::uuid AND e.created_by=sqlc.arg(courtesy_by)::uuid
   AND r.roles[1]::text='guest-contributor' AND EXISTS(
     SELECT FROM document d WHERE d.id=e.parent_id AND d.doc_type='excalidraw' AND d.draft_expires_at IS NULL)))
ORDER BY r.id LIMIT 1;

-- name: OfferGrantState :one
-- Re-read the offer after guest session issuance, before a new grant is written.
SELECT count(c.id) FILTER (WHERE c.actor_id=sqlc.arg(actor)::uuid
 AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp()))>0 AS held,
 COALESCE(r.use_limit<=count(c.id),false)::boolean AS used_up
FROM membership_request r LEFT JOIN credential c ON c.granted_via=r.id
WHERE r.id=sqlc.arg(offer)::uuid AND r.state='open'
 AND (r.expires_at IS NULL OR r.expires_at>statement_timestamp())
GROUP BY r.id;

-- name: OfferBearersGrantState :one
-- The same read for an offer whose bearer receives two credentials, the entry role and the offered role: a use is a bearer.
SELECT count(c.id) FILTER (WHERE c.actor_id=sqlc.arg(actor)::uuid
 AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp()))>0 AS held,
 COALESCE(r.use_limit<=count(DISTINCT c.actor_id),false)::boolean AS used_up
FROM membership_request r LEFT JOIN credential c ON c.granted_via=r.id
WHERE r.id=sqlc.arg(offer)::uuid AND r.state='open'
 AND (r.expires_at IS NULL OR r.expires_at>statement_timestamp())
GROUP BY r.id;

-- name: InsertOfferGuest :one
SELECT create_guest_graph('Guest','',sqlc.arg(deadline)::timestamptz)::uuid AS id;

-- name: LinkOfferGuestSession :exec
UPDATE guest SET session_ref=sqlc.arg(handle)::text WHERE id=sqlc.arg(id)::uuid;

-- name: SweepOffers :exec
WITH expired AS (
 DELETE FROM entity e USING membership_request r
 WHERE e.id=r.id AND r.kind='membership_offer'
   AND (r.state='cancelled' OR r.expires_at<=statement_timestamp())
 RETURNING e.id
)
DELETE FROM credential WHERE granted_via IN (SELECT id FROM expired);

-- name: ListLiveOffers :many
SELECT r.id,e.created_by AS issuer,e.created_at,r.roles[1]::text AS role,r.expires_at
FROM entity e JOIN membership_request r ON r.id=e.id
WHERE e.parent_id=sqlc.arg(target)::uuid AND r.kind='membership_offer' AND r.state='open'
 AND e.created_by IS NOT NULL AND cardinality(r.roles)=1
 AND (r.expires_at IS NULL OR r.expires_at>statement_timestamp())
 AND (r.use_limit IS NULL OR r.use_limit>(SELECT count(*) FROM credential c WHERE c.granted_via=r.id))
ORDER BY e.created_at,r.id;

-- name: UpgradeOfferGuest :one
-- Carry grants, authorship, and labels to the admitted user. Matrix event headers keep their original sender.
WITH source AS (
 UPDATE guest SET expires_at=statement_timestamp()
 WHERE id=sqlc.arg(guest)::uuid AND expires_at>statement_timestamp()
   AND EXISTS(SELECT FROM entity e WHERE e.id=sqlc.arg(member)::uuid AND e.entity_type='user')
 RETURNING id
), duplicate_credentials AS (
 DELETE FROM credential c USING source
 WHERE c.actor_id=source.id AND EXISTS(SELECT FROM credential held
  WHERE held.actor_id=sqlc.arg(member)::uuid AND held.resource_id=c.resource_id AND held.role::text=c.role::text)
 RETURNING c.id
), reassigned_credentials AS (
 UPDATE credential c SET actor_id=sqlc.arg(member)::uuid FROM source
 WHERE c.actor_id=source.id AND NOT EXISTS(SELECT FROM duplicate_credentials d WHERE d.id=c.id)
 RETURNING c.actor_id
), notified AS MATERIALIZED (
 SELECT pg_notify('native_stream',sqlc.arg(member)::uuid::text)
 WHERE EXISTS(SELECT FROM reassigned_credentials)
), duplicate_labels AS (
 DELETE FROM label l USING source
 WHERE l.actor_id=source.id AND EXISTS(SELECT FROM label held
  WHERE held.actor_id=sqlc.arg(member)::uuid AND held.entity_id=l.entity_id AND held.value_id=l.value_id)
 RETURNING l.entity_id,l.value_id
), reassigned_labels AS (
 UPDATE label l SET actor_id=sqlc.arg(member)::uuid FROM source
 WHERE l.actor_id=source.id AND NOT EXISTS(SELECT FROM duplicate_labels d WHERE d.entity_id=l.entity_id AND d.value_id=l.value_id)
), reassigned_choices AS (
 UPDATE choice c SET created_by=sqlc.arg(member)::uuid FROM source WHERE c.created_by=source.id
), reassigned_uploads AS (
 UPDATE file f SET created_by=sqlc.arg(member)::uuid FROM source WHERE f.created_by=source.id
), reassigned_entities AS (
 UPDATE entity e SET created_by=sqlc.arg(member)::uuid,updated_at=now()
 FROM source WHERE e.created_by=source.id
)
SELECT EXISTS(SELECT FROM source) AS upgraded
OFFSET (SELECT count(*) * 0 FROM notified);
