-- name: BeginNotificationIntake :one
UPDATE outbox SET notification_intake_complete=true
WHERE id=sqlc.arg(outbox_id)::bigint AND NOT notification_intake_complete
RETURNING id,kind,aggregate_id,payload,created_at,
          (created_at<statement_timestamp()-make_interval(secs=>(
              SELECT (options#>>'{notifications,activation_max_age_seconds}')::int
              FROM entity_type_config WHERE entity_type='platform')))::boolean AS activation_expired;

-- name: NotificationEventPurposes :many
SELECT id,name,options FROM attribute_type
WHERE kind='notification' AND options->'source_kinds' ? sqlc.arg(source_kind)::text
ORDER BY name;

-- name: NotificationStartupPurposes :many
WITH sources AS (SELECT unnest(sqlc.arg(sources)::text[]) AS kind)
SELECT s.kind::text AS source_kind, COALESCE(t.name, '')::text AS purpose, t.options
FROM sources s
LEFT JOIN attribute_type t ON t.kind='notification' AND t.options->'source_kinds' ? s.kind;

-- name: NotificationRecipientDecisions :many
WITH selectors AS MATERIALIZED (
    SELECT (s.value->>'purpose_id')::uuid AS purpose_id,(s.value->>'resource_id')::uuid AS resource_id,
           (s.value->>'exclude')::uuid AS excluded,(s.value->>'actor_type')::text AS actor_type,
           (s.value->>'resource_type')::text AS resource_type,(s.value->>'only_actor')::uuid AS only_actor,
           ARRAY(SELECT value::uuid FROM jsonb_array_elements_text(s.value->'resource_ids')) AS resource_ids,
           ARRAY(SELECT value::uuid FROM jsonb_array_elements_text(s.value->'exclude_others')) AS excluded_others,
           ARRAY(SELECT value::uuid FROM jsonb_array_elements_text(s.value->'recipients')) AS recipients,
           ARRAY(SELECT value::authz_relation FROM jsonb_array_elements_text(s.value->'roles')) AS roles,
           ARRAY(SELECT value::authz_audience FROM jsonb_array_elements_text(s.value->'audiences')) AS audiences
    FROM jsonb_array_elements(sqlc.arg(selectors)::jsonb) s(value)
), actor_kinds AS MATERIALIZED (
    SELECT entity_type,authz_audiences FROM entity_type_config WHERE is_actor
), recipients AS (
    -- Each stream below is read in actor id order after the cursor and stopped at the span (a preview's, none for
    -- intake), under the filters the candidates apply, so the first span distinct candidates are found in them.
    -- the named recipients, probed in id order until the span is found
    SELECT s.purpose_id,n.id FROM selectors s
    CROSS JOIN LATERAL (
        SELECT r.id FROM (SELECT DISTINCT u.id FROM unnest(s.recipients) u(id)
                           WHERE u.id>COALESCE(sqlc.narg(after)::uuid,'00000000-0000-0000-0000-000000000000') ORDER BY u.id) r
        CROSS JOIN LATERAL (SELECT id,entity_type FROM entity WHERE id=r.id OFFSET 0) e
        WHERE e.entity_type=ANY(ARRAY(SELECT k.entity_type FROM actor_kinds k))
          AND e.id IS DISTINCT FROM s.excluded AND NOT e.id=ANY(s.excluded_others)
          AND (s.only_actor IS NULL OR s.only_actor=e.id) AND (s.actor_type IS NULL OR s.actor_type=e.entity_type::text)
          AND NOT EXISTS (SELECT FROM parked_actor parked WHERE parked.id=e.id)
        ORDER BY r.id LIMIT sqlc.narg(span)::int) n
    UNION
    -- the holders of each role on each resource, one kind at a time (credential_holders_typed)
    SELECT s.purpose_id,h.id FROM selectors s
    CROSS JOIN LATERAL unnest(array_append(s.resource_ids,s.resource_id)) resource(id)
    CROSS JOIN LATERAL unnest(s.roles) role(name)
    JOIN actor_kinds k ON s.actor_type IS NULL OR s.actor_type=k.entity_type::text
    CROSS JOIN LATERAL (
        SELECT c.actor_id AS id FROM credential c
        WHERE c.resource_id=resource.id AND c.role::authz_relation=role.name AND c.actor_type=k.entity_type
          AND c.actor_id>COALESCE(sqlc.narg(after)::uuid,'00000000-0000-0000-0000-000000000000')
          AND (s.resource_type IS NULL OR c.resource_type::text=s.resource_type)
          AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp())
          AND c.actor_id IS DISTINCT FROM s.excluded AND NOT c.actor_id=ANY(s.excluded_others)
          AND (s.only_actor IS NULL OR s.only_actor=c.actor_id)
          AND NOT EXISTS (SELECT FROM parked_actor parked WHERE parked.id=c.actor_id)
        ORDER BY c.resource_id,c.role,c.actor_type,c.actor_id LIMIT sqlc.narg(span)::int) h
    UNION
    -- an audience is every actor of its kinds, one kind at a time (idx_entity_type_id)
    SELECT s.purpose_id,a.id FROM selectors s
    JOIN actor_kinds k ON k.authz_audiences && s.audiences AND (s.actor_type IS NULL OR s.actor_type=k.entity_type::text)
    CROSS JOIN LATERAL (
        SELECT e.id FROM entity e WHERE e.entity_type=k.entity_type
          AND e.id>COALESCE(sqlc.narg(after)::uuid,'00000000-0000-0000-0000-000000000000')
          AND e.id IS DISTINCT FROM s.excluded AND NOT e.id=ANY(s.excluded_others)
          AND (s.only_actor IS NULL OR s.only_actor=e.id)
          AND NOT EXISTS (SELECT FROM parked_actor parked WHERE parked.id=e.id)
        ORDER BY e.id LIMIT sqlc.narg(span)::int) a
), candidates AS MATERIALIZED (
    -- A purpose addressed to actors outside the source (an invitee, an applicant) names the privilege they hold
    -- on it in source_privilege; every other recipient must READ the source.
    SELECT e.id AS recipient_id,e.entity_type,c.purpose_id,
           COALESCE((t.options->>'source_privilege')::authz_privilege,sqlc.arg(privilege)::authz_privilege) AS privilege
    FROM recipients c CROSS JOIN LATERAL (SELECT id,entity_type FROM entity WHERE id=c.id OFFSET 0) e
    JOIN selectors s ON s.purpose_id=c.purpose_id
    JOIN attribute_type t ON t.id=c.purpose_id
    JOIN entity_type_config et ON et.entity_type=e.entity_type
    WHERE et.is_actor AND c.id IS DISTINCT FROM s.excluded AND NOT c.id=ANY(s.excluded_others)
      AND (s.only_actor IS NULL OR s.only_actor=e.id) AND (s.actor_type IS NULL OR s.actor_type=e.entity_type::text) AND NOT EXISTS (SELECT FROM parked_actor parked WHERE parked.id=e.id)
      AND (sqlc.narg(after)::uuid IS NULL OR e.id>sqlc.narg(after)::uuid)
), taken AS MATERIALIZED (
    -- a preview's span is the first span distinct candidates after its cursor, each with all its purposes, whoever may
    -- read the source; intake passes no span
    SELECT r.recipient_id,r.entity_type,r.purpose_id,r.privilege FROM (
        SELECT c.*,dense_rank() OVER (ORDER BY c.recipient_id) AS n FROM candidates c) r
    WHERE sqlc.narg(span)::int IS NULL OR r.n<=sqlc.narg(span)::int
), verdicts AS MATERIALIZED (
    SELECT a.recipient_id,a.privilege,COALESCE((SELECT verdict.allowed FROM authz_native_check(authz_subject_of(a.recipient_id,a.recipient_id),
           ARRAY[ROW(sqlc.arg(source_id)::uuid,a.privilege)::authz_demand],false) verdict),false) AS allowed
    FROM (SELECT DISTINCT recipient_id,privilege FROM taken) a
)
-- The span's candidates all return, with whether the source may be read for each, so a preview knows where its span
-- ended even when none of them may read it; intake keeps only the readers. A reader's push slots left this minute are the
-- platform's maximum less its recent push deliveries. The verdicts are a hashed set and the deliveries a keyed probe, so no
-- join of two candidate sets is left for the planner to nest.
SELECT c.recipient_id,c.entity_type,t.id AS purpose_id,t.name AS purpose,u.email AS address,
       COALESCE(u.first_name,'')::text AS first_name,p.in_app,p.email,p.push,
       GREATEST(0,(SELECT (options#>>'{notifications,push,max_per_minute}')::int FROM entity_type_config WHERE entity_type='platform')
        -COALESCE(pushed.n,0))::int AS remaining,
       ((c.recipient_id,c.privilege) IN (SELECT v.recipient_id,v.privilege FROM verdicts v WHERE v.allowed))::boolean AS reader
FROM taken c
JOIN attribute_type t ON t.id=c.purpose_id
LEFT JOIN notification_preference p ON p.purpose_id=t.id AND p.user_id=c.recipient_id
LEFT JOIN "user" u ON u.id=c.recipient_id
LEFT JOIN LATERAL (
    SELECT count(*)::int AS n FROM notification_delivery d
    JOIN attribute_type dt ON dt.kind='notification' AND dt.name=d.purpose
    WHERE d.recipient_id=c.recipient_id AND d.channel='push' AND d.created_at>=date_trunc('minute',statement_timestamp())
      AND dt.options#>>'{debounce,push,mode}' IS DISTINCT FROM 'digest') pushed ON true
WHERE sqlc.narg(span)::int IS NOT NULL OR (c.recipient_id,c.privilege) IN (SELECT v.recipient_id,v.privilege FROM verdicts v WHERE v.allowed)
ORDER BY c.recipient_id,t.name;

-- name: NotificationFaceValues :many
SELECT e.id,e.entity_type::text AS type,p.display_name::text AS display_name,COALESCE(u.first_name,'')::text AS first_name,COALESCE(u.email,'')::text AS email
FROM entity e JOIN profile p ON p.entity_id=e.id LEFT JOIN "user" u ON u.id=e.id
WHERE e.id=ANY(sqlc.arg(ids)::uuid[]) AND NOT EXISTS (SELECT FROM parked_actor a WHERE a.id=e.id);

-- name: NotificationRouteParts :many
WITH route_nodes AS MATERIALIZED (
    SELECT DISTINCT ancestor.id
    FROM unnest(sqlc.arg(ids)::uuid[]) requested(id)
    CROSS JOIN LATERAL entity_ancestors(requested.id) ancestor(id,entity_type,depth)
)
SELECT e.id,e.parent_id,route.parts::text[] AS parts,
       (parent.parent_id=parent.id OR route.global_handle OR route.via)::boolean AS root
FROM route_nodes n JOIN entity e ON e.id=n.id
JOIN entity parent ON parent.id=e.parent_id
JOIN entity grandparent ON grandparent.id=parent.parent_id
JOIN entity_type_config cfg ON cfg.entity_type=e.entity_type
LEFT JOIN template t ON t.id=parent.id LEFT JOIN template_kind body ON body.kind=t.kind
LEFT JOIN post p ON p.id=e.id LEFT JOIN document d ON d.id=e.id
CROSS JOIN LATERAL ( -- the rule selection of boot_header.sql's route: a via_type declaration is a URL root
 SELECT CASE WHEN rule.via_type IS NULL THEN rule.prefix ELSE lead.parts||rule.prefix END||ARRAY[COALESCE(rule.fixed_handle,e.handle)] AS parts,
  rule.global_handle,rule.via_type IS NOT NULL AS via
 FROM (SELECT r.* FROM entity_route_rules(parent.entity_type,NULL::text,body.body_root_type,
   CASE WHEN grandparent.entity_type='space' THEN 2 ELSE 1 END) r(child_type,child_kind,prefix,global_handle,canonical,via_type,fixed_handle)
   WHERE r.via_type IS NULL
  UNION ALL SELECT r.* FROM entity_route_rules(grandparent.entity_type,NULL::text,NULL,1)
   r(child_type,child_kind,prefix,global_handle,canonical,via_type,fixed_handle) WHERE r.via_type=parent.entity_type) rule
 LEFT JOIN LATERAL (SELECT f.prefix||f.fixed_handle AS parts FROM entity_route_declarations f
  WHERE f.child_type=grandparent.entity_type AND f.fixed_handle IS NOT NULL AND 'platform'=ANY(f.parent_types)) lead
  ON rule.via_type IS NOT NULL
 WHERE rule.canonical AND rule.child_type=e.entity_type AND COALESCE(rule.fixed_handle,e.handle) IS NOT NULL
  AND (rule.via_type IS NULL OR lead.parts IS NOT NULL)
  AND entity_route_kind_matches(rule.child_kind,COALESCE(p.content_kind::text,d.doc_type::text))
) route
WHERE NOT face_is_fixed(cfg.options);

-- name: PendingNotificationInvitation :one
SELECT e.parent_id AS resource, (o.payload#>>'{attribution,effective}')::uuid AS author,
       parent.entity_type::text AS resource_type, r.roles::text[] AS roles,
       COALESCE(r.email,'')::text AS address, COALESCE(r.message,'')::text AS message
FROM outbox o
JOIN membership_request r ON r.id=(o.payload->>'request_id')::uuid
JOIN entity e ON e.id=r.id AND e.parent_id=o.aggregate_id
JOIN entity parent ON parent.id=e.parent_id AND parent.entity_type IN ('space','organization')
WHERE o.id=sqlc.arg(outbox_id)::bigint AND r.kind='platform_invitation'
  AND r.state='invited' AND r.email IS NOT NULL
  AND (r.expires_at IS NULL OR r.expires_at>statement_timestamp());

-- name: InsertNotificationRows :many
WITH drafts AS MATERIALIZED (
    SELECT (v->>'id')::uuid AS id,(v->>'recipient_id')::uuid AS recipient_id,(v->>'type_id')::uuid AS type_id,
           v->>'purpose' AS purpose,v->>'channel' AS channel,NULLIF(v->'destination','null'::jsonb) AS destination,
           NULLIF(v->'payload','null'::jsonb) AS payload,v->>'selector' AS selector
    FROM jsonb_array_elements(sqlc.arg(rows)::jsonb) v
), inbox AS (
    INSERT INTO notification(id,recipient_id,outbox_id,payload,type_id,created_at)
    SELECT d.id,d.recipient_id,sqlc.arg(outbox_id)::bigint,d.payload,d.type_id,sqlc.arg(created_at)::timestamptz
    FROM drafts d WHERE d.channel='inapp'
    ON CONFLICT (created_at,recipient_id,outbox_id,type_id) DO NOTHING
    RETURNING recipient_id
), deliveries AS (
    INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,destination,payload)
    SELECT sqlc.arg(outbox_id)::bigint,d.purpose,d.recipient_id,
           COALESCE(d.selector,CASE WHEN d.recipient_id IS NULL THEN 'platform_support' ELSE 'actor' END),
           d.channel,d.destination,d.payload
    FROM drafts d WHERE d.channel<>'inapp'
    ON CONFLICT (outbox_id,purpose,destination_key,channel) DO NOTHING
)
SELECT DISTINCT recipient_id FROM inbox ORDER BY recipient_id;

-- name: CapNotificationInbox :exec
-- After intake, in its transaction, each recipient that received rows keeps its newest inbox_cap rows, the new ones
-- ranked among them by their own time (#413).
-- The recipients' rows are read once by their keys (idx_notification_retained) and ranked per recipient (#62).
DELETE FROM notification n USING (
    SELECT o.created_at,o.id FROM (
        SELECT o.created_at,o.id,row_number() OVER (PARTITION BY o.recipient_id ORDER BY o.created_at DESC,o.id DESC) AS position
        FROM notification o WHERE o.recipient_id=ANY(sqlc.arg(recipients)::uuid[])
    ) o WHERE o.position>sqlc.arg(inbox_cap)::int
) old
WHERE n.created_at=old.created_at AND n.id=old.id;

-- name: NotificationContactSource :one
SELECT sender.id AS sender,recipient.entity_type::text AS recipient_type,COALESCE(m.payload->>'body','')::text AS body
FROM message m JOIN entity recipient ON recipient.id=m.scope_id JOIN entity sender ON sender.id=m.sender_id
JOIN attribute_type t ON t.id=m.kind_id AND t.kind=m.kind
WHERE m.id=sqlc.arg(message_id)::uuid AND m.scope_id=sqlc.arg(recipient)::uuid
  AND t.namespace='native' AND t.name='contact' AND public.actor_active(sender.id);

-- name: NotificationMembershipSource :one
SELECT resource.entity_type::text AS resource_type, target.entity_type::text AS target_type,
       -- The organization application dialog submits its free-text note as a single answer at order zero.
       COALESCE(NULLIF(request.message,''),CASE
           WHEN resource.entity_type='organization' AND request.kind='membership_application'
             AND request.answers->1 IS NULL AND request.answers#>'{0,sort_order}'='0'::jsonb
           THEN request.answers#>>'{0,value}' END,'')::text AS message, target.parent_id AS target_parent,
       COALESCE(request.invited_to_parent,false)::boolean AS invited_to_parent,
       COALESCE(request.expires_at<=statement_timestamp(),false)::boolean AS request_expired,
       CASE WHEN parent.entity_type='space' THEN 'Subspace' ELSE 'Space' END::text AS scope_type,
       COALESCE(request.state,'')::text AS request_state,
       COALESCE(request.kind::text,'')::text AS request_kind,
       ARRAY(SELECT DISTINCT c.resource_id FROM credential c
           WHERE c.resource_id IN (resource.id,target.id)
             AND c.role::text=sqlc.arg(admin_role)::text
             AND (c.expires_at IS NULL OR c.expires_at>statement_timestamp())
             AND public.actor_active(c.actor_id)
       )::uuid[] AS administered
FROM entity resource JOIN entity parent ON parent.id=resource.parent_id CROSS JOIN entity target
LEFT JOIN membership_request request ON request.id=sqlc.narg(request_id)::uuid
    AND request.actor_id=target.id
    AND EXISTS (SELECT FROM entity e WHERE e.id=request.id AND e.parent_id=resource.id)
WHERE resource.id=sqlc.arg(resource_id)::uuid AND target.id=sqlc.arg(target_id)::uuid
    AND resource.authoring_scope_id IS NULL AND public.actor_active(target.id);

-- name: NotificationSpaceAdmins :many
SELECT DISTINCT membership.resource_id AS space_id, admin.actor_id AS recipient_id,
       CASE WHEN parent.entity_type='space' THEN 'Subspace' ELSE 'Space' END::text AS scope_type
FROM credential membership
JOIN entity scope ON scope.id=membership.resource_id
JOIN entity parent ON parent.id=scope.parent_id
JOIN credential admin ON admin.resource_id=scope.id AND admin.role::text IN ('admin','lead')
WHERE membership.actor_id=sqlc.arg(member_id)::uuid AND membership.resource_type='space'
    AND membership.role::text IN ('member','admin','lead') AND scope.authoring_scope_id IS NULL
    AND (membership.expires_at IS NULL OR membership.expires_at>statement_timestamp())
    AND (admin.expires_at IS NULL OR admin.expires_at>statement_timestamp());

-- name: NotificationContentSource :one
SELECT e.parent_id, parent.entity_type::text AS parent_type, p.content_kind::text AS kind,
       e.created_by AS creator, COALESCE(p.published_by,e.created_by)::uuid AS publisher, COALESCE(scope.id,'00000000-0000-0000-0000-000000000000')::uuid AS space_id,
       COALESCE((visibility.value).string_value,'published')::text AS visibility,
       CASE WHEN scope_parent.entity_type='space' THEN 'Subspace' ELSE 'Space' END::text AS scope_type,
       COALESCE((SELECT d.doc_type::text FROM entity child JOIN document d ON d.id=child.id
                 WHERE child.parent_id=e.id AND d.role='content' LIMIT 1),'')::text AS document_type,
       ARRAY(SELECT DISTINCT l.actor_id FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id
             JOIN choice c ON c.choice_set_id=cs.id JOIN label l ON l.value_id=c.id
             WHERE cs.owner_entity_id=e.id AND l.entity_id=e.id AND l.actor_id IS NOT NULL
               AND a.namespace='core' AND a.name='poll_option')::uuid[] AS voters,
       p.starts_at,p.ends_at,p.starts_on,p.ends_on,
       COALESCE(profile.display_name,'')::text AS title,profile.description,
       profile.location,
       COALESCE((SELECT c.value FROM label l JOIN choice c ON c.id=l.value_id JOIN choice_set cs ON cs.id=c.choice_set_id
                 JOIN attribute_type a ON a.id=cs.attribute_type_id
                 WHERE l.entity_id=e.id AND a.namespace='core' AND a.name='event_type' LIMIT 1),'event')::text AS event_type
FROM post p JOIN entity e ON e.id=p.id JOIN entity parent ON parent.id=e.parent_id
LEFT JOIN entity scope ON scope.id=entity_space(e.id)
LEFT JOIN entity scope_parent ON scope_parent.id=scope.parent_id
LEFT JOIN profile ON profile.entity_id=e.id
LEFT JOIN entity_fact visibility ON visibility.entity_id=e.id AND visibility.fact_id='draft_filter'
WHERE p.id=sqlc.arg(post_id)::uuid AND e.authoring_scope_id IS NULL;
