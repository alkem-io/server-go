-- Plan catalogue, assignment and entitlement queries.
-- Privilege enforcement is in the app service; these queries are data-only.

-- name: GetPlans :many
-- A scope is one index range. With no scope, the enum bounds include the whole catalogue.
WITH plans AS MATERIALIZED (
    SELECT lp.* FROM license_plan lp
    WHERE lp.scope BETWEEN COALESCE(sqlc.narg(scope)::public.authz_entity_type, enum_first(NULL::public.authz_entity_type))
                       AND COALESCE(sqlc.narg(scope)::public.authz_entity_type, enum_last(NULL::public.authz_entity_type))
), entitlements AS MATERIALIZED (
    SELECT pe.plan_id,pe.entitlement,pe.quantity FROM plan_entitlement pe
    WHERE pe.plan_id=ANY(ARRAY(SELECT p.id FROM plans p))
)
SELECT sqlc.embed(lp), COALESCE(pe.entitlement, '')::text AS entitlement, pe.quantity,
       (pe.plan_id IS NOT NULL)::boolean AS has_entitlement
FROM plans lp
-- The entitlement set is already limited to these plans. A full join preserves empty plans and combines the sets once.
FULL JOIN entitlements pe ON pe.plan_id=lp.id
ORDER BY lp.sort_order, lp.name, pe.entitlement;

-- name: GetPlanByID :many
SELECT sqlc.embed(lp), COALESCE(pe.entitlement, '')::text AS entitlement, pe.quantity,
       (pe.plan_id IS NOT NULL)::boolean AS has_entitlement
FROM license_plan lp
LEFT JOIN plan_entitlement pe ON pe.plan_id = lp.id
WHERE lp.id = $1
ORDER BY pe.entitlement;

-- name: CreateLicensePlan :one
INSERT INTO license_plan (name,scope,tier,sort_order,enabled,requires_contact,auto_assign_to,pricing)
VALUES (sqlc.arg(name)::text,sqlc.arg(scope)::public.authz_entity_type,sqlc.narg(tier)::text,
    COALESCE(sqlc.narg(sort_order)::int,0),COALESCE(sqlc.narg(enabled)::boolean,true),
    COALESCE(sqlc.narg(requires_contact)::boolean,false),COALESCE(sqlc.narg(auto_assign_to)::authz_entity_type[],'{}'),
    sqlc.narg(pricing)::jsonb)
RETURNING id;

-- name: UpdateLicensePlan :one
UPDATE license_plan
SET name = sqlc.arg(name)::text,
    scope = sqlc.arg(scope)::public.authz_entity_type,
    tier = sqlc.narg(tier)::text,
    sort_order = COALESCE(sqlc.narg(sort_order)::int,0),
    enabled = COALESCE(sqlc.narg(enabled)::boolean,true),
    requires_contact = COALESCE(sqlc.narg(requires_contact)::boolean,false),
    auto_assign_to = COALESCE(sqlc.narg(auto_assign_to)::authz_entity_type[],'{}'),
    pricing = sqlc.narg(pricing)::jsonb
WHERE id = sqlc.arg(id)::uuid
RETURNING id;

-- name: ReplacePlanEntitlements :exec
-- Caller runs this inside the same transaction as the plan write.
-- Delete all existing entitlements for the plan and insert the new set.
-- Passing an empty JSON array results in no inserts (plan has no entitlements).
INSERT INTO plan_entitlement (plan_id, entitlement, quantity)
SELECT $1, (e->>'entitlement')::text, (e->>'quantity')::int
FROM jsonb_array_elements($2::jsonb) AS e
ON CONFLICT (plan_id, entitlement) DO UPDATE SET quantity = EXCLUDED.quantity;

-- name: DeletePlanEntitlements :exec
DELETE FROM plan_entitlement WHERE plan_id = $1;

-- name: DeleteLicensePlan :execrows
-- Fails with a FK violation (plan_assignment.plan_id ON DELETE RESTRICT)
-- if active assignments exist; caller maps the error to ErrForbidden.
DELETE FROM license_plan WHERE id = $1;

-- name: AssignPlan :one
INSERT INTO plan_assignment (plan_id, target_entity_id, assigned_by, expires_at, external_ref)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, plan_id, target_entity_id, assigned_by, assigned_at, expires_at, external_ref;

-- name: RevokePlan :one
DELETE FROM plan_assignment WHERE id = $1 RETURNING target_entity_id;

-- name: AccountPlanFloorMissing :one
WITH affected AS MATERIALIZED (
    SELECT e.id FROM entity e WHERE e.entity_type='account' AND e.id=ANY(ARRAY(
        SELECT target_entity_id FROM plan_assignment WHERE plan_id=sqlc.narg(plan)::uuid
        UNION ALL
        SELECT sqlc.narg(target)::uuid
    ))
), permanent AS MATERIALIZED (
    -- The exact key set can be sparse even when an unrelated account holds most assignments.
    -- Bounding it by its endpoints gives the generic plan an index range for that set.
    SELECT a.target_entity_id,a.plan_id
    FROM (SELECT array_agg(id ORDER BY id) AS ids FROM affected) targets
    CROSS JOIN LATERAL (
        SELECT target_entity_id,plan_id FROM plan_assignment
        WHERE target_entity_id=ANY(targets.ids) AND expires_at IS NULL
          AND target_entity_id BETWEEN targets.ids[1] AND targets.ids[cardinality(targets.ids)]
        OFFSET 0
    ) a
), enabled_plans AS MATERIALIZED (
    SELECT p.id FROM license_plan p
    WHERE p.id=ANY(ARRAY(SELECT DISTINCT plan_id FROM permanent)) AND p.scope='account' AND p.enabled
)
SELECT EXISTS (
    SELECT id FROM affected
    EXCEPT
    SELECT a.target_entity_id FROM permanent a WHERE a.plan_id=ANY(ARRAY(SELECT id FROM enabled_plans))
)::boolean AS missing;

-- name: GetPlanAssignment :one
SELECT pa.id, pa.plan_id, pa.target_entity_id, pa.assigned_by, pa.assigned_at, pa.expires_at, pa.external_ref
FROM plan_assignment pa
WHERE pa.id = $1;

-- name: GetTargetEntityType :one
-- Used to validate assign/revoke target scope matches the plan's scope.
SELECT e.entity_type FROM entity e WHERE e.id = $1;

-- name: ReadAccountProgramPlan :one
SELECT e.id AS account, l.id AS plan,
 ARRAY(SELECT a.id FROM plan_assignment a WHERE a.target_entity_id=e.id AND a.plan_id=l.id
   AND (a.expires_at IS NULL OR a.expires_at>transaction_timestamp()) ORDER BY a.id)::uuid[] AS assignments
FROM entity e LEFT JOIN license_plan l ON l.name=sqlc.arg(name)::text AND l.scope='account'
WHERE e.parent_id=sqlc.arg(actor)::uuid AND e.entity_type='account';
