-- name: EnsureSeedStorageTarget :exec
INSERT INTO storage_target(name,kind,endpoint,bucket)
VALUES(sqlc.arg(name)::text,sqlc.arg(kind)::text,sqlc.arg(endpoint)::text,sqlc.narg(bucket)::text)
ON CONFLICT(name) DO NOTHING;

-- name: SeedAssistantExists :one
SELECT EXISTS(SELECT FROM agent WHERE kind::public.authz_entity_kind='assistant')::boolean;

-- name: InsertSeedAssistant :exec
SELECT create_entity_with_profile('service_actor',sqlc.arg(parent)::uuid,sqlc.narg(handle)::text,
 sqlc.narg(display_name)::text,sqlc.narg(tagline)::text,sqlc.narg(description)::text,
 p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(id)::uuid,
 p_detail=>jsonb_build_object('kind','assistant','listed',false,'discovery_scope','direct_link','status','ready'));

-- name: InsertSeedAssistantCapabilities :execrows
INSERT INTO label(entity_id,value_id)
SELECT sqlc.arg(id)::uuid,c.id
FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id JOIN attribute_type a ON a.id=cs.attribute_type_id
WHERE a.namespace='core' AND a.name='assistant_capabilities' AND c.value=ANY(sqlc.arg(capabilities)::text[]);

-- name: SeedTemplateBound :one
SELECT EXISTS(SELECT FROM template_default WHERE owner_entity_id=sqlc.arg(owner)::uuid
 AND slot=sqlc.arg(slot)::text AND template_id IS NOT NULL)::boolean;

-- name: SeedEntityByHandle :one
SELECT id FROM entity WHERE entity_type=sqlc.arg(entity_type)::public.authz_entity_type AND handle=sqlc.arg(handle)::text
 AND (sqlc.narg(parent)::uuid IS NULL OR parent_id=sqlc.narg(parent)::uuid);

-- name: RepairSeedSDGChoices :exec
-- Upgrade exact old seed tuples in place so their choice IDs and selections survive.
UPDATE choice c SET value=goal.value,description=NULL,settings=goal.settings
FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='classification',
 jsonb_to_recordset(sqlc.arg(choices)::jsonb) goal(key text,value text,settings jsonb)
WHERE cs.owner_entity_id=sqlc.arg(template)::uuid AND c.choice_set_id=cs.id
 AND c.value=goal.key AND c.description=goal.value AND c.settings='{}'::jsonb
 AND NOT EXISTS (SELECT FROM choice existing WHERE existing.choice_set_id=cs.id AND existing.value=goal.value);

-- name: SeedOwnerAccount :one
SELECT id FROM entity WHERE parent_id=sqlc.arg(owner)::uuid AND entity_type='account';

-- name: SeedMarkerExists :one
SELECT EXISTS(SELECT FROM entity_marker WHERE name=sqlc.arg(name)::text)::boolean;

-- name: SeedUserByEmail :one
SELECT id FROM "user" WHERE email=sqlc.arg(email)::text;

-- name: SeedHasRole :one
SELECT EXISTS(SELECT FROM credential WHERE actor_id=sqlc.arg(actor)::uuid AND resource_id=sqlc.arg(resource)::uuid
 AND role::public.authz_relation=sqlc.arg(role)::text::public.authz_relation)::boolean;

-- name: SeedPlanExists :one
SELECT EXISTS(SELECT FROM license_plan WHERE name=sqlc.arg(name)::text)::boolean;

-- name: InsertSeedPlan :one
INSERT INTO license_plan(name,scope,tier,sort_order,enabled,requires_contact,auto_assign_to,pricing)
VALUES(sqlc.arg(name)::text,sqlc.arg(scope)::public.authz_entity_type,sqlc.arg(tier)::text,sqlc.arg(sort_order)::integer,
 sqlc.arg(enabled)::boolean,sqlc.arg(requires_contact)::boolean,sqlc.arg(auto_assign_to)::public.authz_entity_type[],sqlc.arg(pricing)::jsonb)
RETURNING id;

-- name: InsertSeedEntitlements :exec
INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
SELECT sqlc.arg(plan)::uuid,e.name,e.quantity
FROM jsonb_to_recordset(sqlc.arg(entitlements)::jsonb) e(name text,quantity integer);

-- name: SeedApplicationFormExists :one
SELECT EXISTS(SELECT FROM entity_attribute v JOIN attribute_type a ON a.id=v.attribute_type_id
 WHERE v.entity_id=sqlc.arg(owner)::uuid AND a.namespace='core' AND a.name='application_form')::boolean;

-- name: SeedLiveSpaceExists :one
SELECT EXISTS(SELECT FROM entity WHERE entity_type='space' AND authoring_scope_id IS NULL)::boolean;

-- name: SeedArchivedFacts :exec
-- The seeded forum categories' archived facts, each written only when absent: true for the archived ids.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
SELECT e.id,e.entity_type,'archived',ROW('boolean',e.id=ANY(sqlc.arg(archived)::uuid[]),NULL,NULL)::public.authz_scalar
FROM entity e WHERE e.id=ANY(sqlc.arg(ids)::uuid[])
ON CONFLICT (entity_id,fact_id) DO NOTHING;
