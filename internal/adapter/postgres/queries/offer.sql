-- name: OfferAdmission :one
WITH offered_role AS (
 SELECT e.id,min(r.grant_privilege::text)::text AS privilege,e.entity_type::text AS target_type,
  COALESCE(bool_and((r.actor_type).entity_type IS NOT DISTINCT FROM 'guest'),false)::boolean AS guest_only,
  COALESCE(max(r.requires_entry_role::text),'')::text AS entry_role -- the entry role the offered role requires, as declared on its rows
 FROM entity e JOIN entity p ON p.id=e.parent_id
 -- The target type's declarations of the role, by their key; a name that is no role matches nothing.
 CROSS JOIN LATERAL (SELECT * FROM credential_allowed_role r WHERE r.resource_type=e.entity_type AND r.resource_id IS NULL
  AND r.role::public.authz_relation=CASE WHEN pg_input_is_valid(sqlc.arg(role)::text,'public.authz_relation')
   THEN sqlc.arg(role)::text::public.authz_relation END OFFSET 0) r
 WHERE e.id=sqlc.arg(target)::uuid AND 'invite'=ANY(r.entry_modes)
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
 CROSS JOIN LATERAL (SELECT value FROM entity_fact f WHERE f.entity_id=a.id AND f.fact_id='allow_guests' OFFSET 0) f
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
-- A link by its token hash (only an offer has one), a guest-enabled whiteboard by its courtesy offer: each branch reads
-- its own key, and OFFSET 0 keeps the shared filters out of the branches so neither reads the offers as a whole.
SELECT r.id,e.parent_id AS target,e.created_by AS issuer,r.roles[1]::text AS role,r.expires_at
FROM (
 SELECT t.id,t.kind,t.state,t.roles,t.expires_at FROM membership_request t WHERE t.token_hash=sqlc.narg(secret_hash)::bytea
 UNION ALL
 SELECT w.id,w.kind,w.state,w.roles,w.expires_at FROM entity o JOIN membership_request w ON w.id=o.id
  JOIN document d ON d.id=o.parent_id AND d.doc_type='excalidraw' AND d.draft_expires_at IS NULL
 WHERE o.entity_type='membership_request' AND o.parent_id=sqlc.narg(whiteboard)::uuid AND o.created_by=sqlc.arg(courtesy_by)::uuid
  AND w.roles[1]::text='guest-contributor'
 OFFSET 0
) r JOIN entity e ON e.id=r.id
WHERE r.kind='membership_offer' AND r.state='open' AND cardinality(r.roles)=1 AND e.created_by IS NOT NULL
 AND (r.expires_at IS NULL OR r.expires_at>statement_timestamp())
ORDER BY r.id LIMIT 1;

-- name: OfferGrantState :one
-- What a redemption decides on, read once before it writes: the bearer's use of the offer (a use is a bearer, so a link
-- that also gives the entry role counts each bearer once), whether the bearer holds the entry role, the admission and
-- capacity of the offered role and of the entry role, and, when asked, whether the issuer still holds INVITE on the target.
-- The capacity and the holders check are read only for a grant still to be made, the holders check under the bound identity
-- the caller sets; the offered role's capacity only when it can be granted: no entry role, or the issuer's standing asked.
WITH uses AS MATERIALIZED (
 SELECT count(c.id) FILTER (WHERE c.actor_id=sqlc.arg(actor)::uuid
  AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp()))>0 AS held,
  COALESCE(r.use_limit<=count(DISTINCT c.actor_id),false) AS used_up
 FROM membership_request r LEFT JOIN credential c ON c.granted_via=r.id
 WHERE r.id=sqlc.arg(offer)::uuid AND r.state='open' AND (r.expires_at IS NULL OR r.expires_at>statement_timestamp())
 GROUP BY r.id
), capacity AS (
 SELECT (k.demand).role::text AS role,COALESCE((k.policy).max_holders,0) AS max_holders,(k.policy).max_holders IS NOT NULL AS limited,
  CASE WHEN (k.policy).max_holders IS NOT NULL THEN membership_role_usage((k.demand).resource,(k.demand).role,
   ((k.demand).actor_type).entity_type,(k.policy).count_scope,true,NULL,sqlc.arg(offer)::uuid) END AS usage
 FROM public.authz_credential_role_selection(ARRAY(
  SELECT ROW(sqlc.arg(target)::uuid,g.role::public.authz_credential_role,
   ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM entity a CROSS JOIN unnest(ARRAY[CASE WHEN sqlc.arg(entry_role)::text='' OR sqlc.arg(standing)::boolean THEN sqlc.arg(role)::text END,
   nullif(sqlc.arg(entry_role)::text,'')]) g(role)
  WHERE a.id=sqlc.arg(actor)::uuid AND g.role IS NOT NULL AND actor_active(a.id)
 ),false,false) k
 WHERE k.admits AND (sqlc.arg(mode)::text='' OR sqlc.arg(mode)::text=ANY((k.policy).entry_modes::text[]))
  AND (SELECT NOT (u.held OR u.used_up) FROM uses u) -- a one-time filter: nothing above is read once the grant is held
)
SELECT u.held::boolean AS held,u.used_up::boolean AS used_up,
 EXISTS(SELECT FROM credential h WHERE h.actor_id=sqlc.arg(actor)::uuid AND h.resource_id=sqlc.arg(target)::uuid
   AND h.role::public.authz_relation=nullif(sqlc.arg(entry_role)::text,'')::public.authz_relation)::boolean AS entry_held,
 (offered.role IS NOT NULL)::boolean AS offered_admitted,COALESCE(offered.limited,false)::boolean AS offered_limited,
 COALESCE(offered.max_holders,0)::integer AS offered_max_holders,COALESCE(offered.usage,0)::bigint AS offered_usage,
 (entry.role IS NOT NULL)::boolean AS entry_admitted,COALESCE(entry.limited,false)::boolean AS entry_limited,
 COALESCE(entry.max_holders,0)::integer AS entry_max_holders,COALESCE(entry.usage,0)::bigint AS entry_usage,
 COALESCE(CASE WHEN sqlc.arg(standing)::boolean AND NOT u.held AND NOT u.used_up THEN EXISTS(
  SELECT FROM public.authz_holders(ARRAY[sqlc.arg(target)::uuid],ARRAY['INVITE']::public.authz_privilege[],
   ARRAY['held']::public.authz_subject_match[],ARRAY[sqlc.arg(issuer)::uuid])) END,false)::boolean AS can_invite
FROM uses u LEFT JOIN capacity offered ON offered.role=sqlc.arg(role)::text
LEFT JOIN capacity entry ON entry.role=nullif(sqlc.arg(entry_role)::text,'');

-- name: InsertOfferGuest :one
SELECT create_guest_graph('Guest','',sqlc.arg(deadline)::timestamptz)::uuid AS id;

-- name: LinkOfferGuestSession :exec
UPDATE guest SET session_ref=sqlc.arg(handle)::text WHERE id=sqlc.arg(id)::uuid;

-- name: SweepOffers :one
WITH expired AS (
 DELETE FROM entity e USING membership_request r
 WHERE e.id=r.id AND r.kind='membership_offer'
   AND (CASE WHEN r.state='cancelled' THEN '-infinity'::timestamptz ELSE r.expires_at END)<=statement_timestamp()
 RETURNING e.id,e.parent_id
), removed AS (
 DELETE FROM credential c USING expired
 WHERE c.granted_via=expired.id
 RETURNING c.actor_id,c.actor_type,c.resource_id,c.role::text AS role
), deadlines AS (
 SELECT actor_id,actor_type FROM credential
 WHERE expires_at>sqlc.narg(previous)::timestamptz AND expires_at<=statement_timestamp()
 UNION ALL
 SELECT id,'guest'::authz_entity_type FROM guest
 WHERE expires_at>sqlc.narg(previous)::timestamptz AND expires_at<=statement_timestamp()
)
SELECT statement_timestamp()::timestamptz AS swept_at,
 ARRAY(SELECT DISTINCT parent_id FROM expired)::uuid[] AS targets,
 ARRAY(SELECT actor_id FROM deadlines UNION SELECT actor_id FROM removed)::uuid[] AS actors,
 ARRAY(SELECT actor_type::text FROM removed UNION SELECT actor_type::text FROM deadlines)::text[] AS holder_types,
 lost.actors::uuid[] AS lost_actors,lost.resources::uuid[] AS lost_resources,lost.roles::text[] AS lost_roles
FROM (SELECT array_agg(actor_id) AS actors,array_agg(resource_id) AS resources,array_agg(role) AS roles FROM removed) lost;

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
