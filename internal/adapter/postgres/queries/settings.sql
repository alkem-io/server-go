-- Setting-kind writes follow the declared attribute or fact carrier.
-- Authorization (write privilege or own-actor) and the
-- target-entity-type check are enforced in the app service.

-- name: GetSettingType :one
SELECT t.id,
       COALESCE(t.options -> 'privileges' ->> 'write', '')::text AS write_privilege,
       t.allowed_entity_types AS etype,
       (t.value_schema IS NOT NULL)::boolean AS has_schema
FROM attribute_type t
WHERE t.namespace = sqlc.arg('namespace')::text
  AND t.name = sqlc.arg('name')::text
  AND t.kind = 'setting';

-- name: GetSettingActorType :one
SELECT e.entity_type FROM entity e JOIN entity_type_config c USING(entity_type)
WHERE e.id=sqlc.arg(id)::uuid AND c.is_actor;

-- name: ReadStoredSetting :one
SELECT value FROM entity_attribute
WHERE entity_id=sqlc.arg(entity)::uuid AND attribute_type_id=sqlc.arg(attribute_type_id)::uuid;

-- name: SetEntitySetting :one
WITH input AS MATERIALIZED (
 SELECT e.id AS owner,e.entity_type,a.id AS attribute_type_id,a.authz_fact_name,
  sqlc.arg(value)::jsonb AS value,sqlc.narg(updated_by)::uuid AS author
 FROM entity e CROSS JOIN attribute_type a
 WHERE e.id=sqlc.arg(entity)::uuid AND a.id=sqlc.arg(attribute_type_id)::uuid AND a.kind='setting'
), attribute AS (
 INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by,updated_at)
 SELECT owner,attribute_type_id,value,author,now() FROM input WHERE authz_fact_name IS NULL
 ON CONFLICT (entity_id,attribute_type_id)
 DO UPDATE SET value=EXCLUDED.value,updated_by=EXCLUDED.updated_by,updated_at=now()
 RETURNING entity_id,(old).value AS previous -- (old): sqlc cannot resolve old.value in a CTE insert
), fact AS (
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT i.owner,i.entity_type,f.fact_id,ROW(f.value_kind,
  CASE WHEN f.value_kind='boolean' THEN (i.value#>>'{}')::boolean END,
  CASE WHEN f.value_kind='number' THEN (i.value#>>'{}')::numeric END,
  CASE WHEN f.value_kind='string' THEN i.value#>>'{}' END)::public.authz_scalar
 FROM input i JOIN fact_type f ON f.fact_id=i.authz_fact_name AND f.entity_type=i.entity_type
 WHERE f.machine IS NULL AND jsonb_typeof(i.value)=f.value_kind::text
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value
 RETURNING entity_id
), touched AS (
 UPDATE entity SET updated_at=now()
 WHERE id IN (SELECT entity_id FROM attribute UNION ALL SELECT entity_id FROM fact)
 RETURNING id
)
-- previous: the attribute value this write replaced, NULL on a first write or for a fact-backed setting
SELECT EXISTS(SELECT FROM touched)::boolean AS written,EXISTS(SELECT FROM attribute)::boolean AS attribute,
 (SELECT a.previous FROM attribute a)::jsonb AS previous;

-- name: ReadFactSettings :many
-- For setSettings: the namespace's fact-backed settings declared for the entity's type,
-- with the entity's stored fact value or the fact's default, so a whole object setting splits these keys to their facts.
SELECT a.name,ft.value_kind,
 COALESCE((f.value).kind::text,'')::text AS stored_kind,
 COALESCE((f.value).boolean_value,false)::boolean AS stored_boolean,
 COALESCE((f.value).number_value::text,'')::text AS stored_number,
 COALESCE((f.value).string_value,'')::text AS stored_text,
 COALESCE((ft.default_value).kind::text,'')::text AS default_kind,
 COALESCE((ft.default_value).boolean_value,false)::boolean AS default_boolean,
 COALESCE((ft.default_value).number_value::text,'')::text AS default_number,
 COALESCE((ft.default_value).string_value,'')::text AS default_text
FROM entity e
JOIN fact_type ft ON ft.entity_type=e.entity_type AND ft.machine IS NULL
JOIN attribute_type a ON a.namespace=sqlc.arg(namespace)::text AND a.kind='setting' AND a.authz_fact_name=ft.fact_id
 AND (cardinality(a.allowed_entity_types)=0 OR e.entity_type=ANY(a.allowed_entity_types))
LEFT JOIN entity_fact f ON f.entity_id=e.id AND f.fact_id=ft.fact_id
WHERE e.id=sqlc.arg(id)::uuid;

-- name: ReadActorSettingFacts :many
-- Owners and held privileges come from the admitted actor faces in the same read scope.
WITH actors AS MATERIALIZED (
 SELECT e.id,e.entity_type,string_to_array(held.privileges,',') AS privileges
 FROM ROWS FROM (unnest(sqlc.arg(owners)::uuid[]),unnest(sqlc.arg(privileges)::text[])) held(owner,privileges)
 CROSS JOIN LATERAL (SELECT e.id,e.entity_type FROM entity e WHERE e.id=held.owner OFFSET 0) e
), configs AS MATERIALIZED (
 SELECT cfg.entity_type,(cfg.read_projection).fields AS fields,cfg.read_field_privileges
 FROM (SELECT DISTINCT entity_type FROM actors) k
 CROSS JOIN LATERAL (SELECT cfg.* FROM entity_type_config cfg
  WHERE cfg.entity_type=k.entity_type AND cfg.is_actor OFFSET 0) cfg
), settings AS MATERIALIZED (
 SELECT c.entity_type,b.path,b.privilege,ft.fact_id,ft.value_kind,ft.default_value
 FROM configs c CROSS JOIN LATERAL (
  SELECT (p.binding).path AS path,(r.rule).privilege::text AS privilege
  FROM (SELECT unnest(c.fields) AS binding) p
  JOIN (SELECT unnest(c.read_field_privileges) AS rule) r ON (r.rule).field=(p.binding).field
  WHERE (p.binding).path[1]='settings' AND cardinality((p.binding).path)>1
  OFFSET 0
 ) b
 CROSS JOIN LATERAL (SELECT at.authz_fact_name FROM attribute_type at
  WHERE at.namespace='core' AND at.kind='setting'
   AND at.name=b.path[cardinality(b.path)]::text OFFSET 0) at
 -- Seek each fact type once: an equality scan can otherwise re-read the tiny registry for every binding.
 CROSS JOIN LATERAL (SELECT ft.fact_id,ft.value_kind,ft.default_value FROM (SELECT ft.* FROM fact_type ft
  WHERE (ft.fact_id,ft.entity_type)>=(at.authz_fact_name,c.entity_type) ORDER BY ft.fact_id,ft.entity_type LIMIT 1) ft
  WHERE ft.entity_type=c.entity_type AND ft.fact_id=at.authz_fact_name) ft
 ORDER BY c.entity_type
), requested AS MATERIALIZED (
 SELECT e.id,b.path,b.fact_id,b.value_kind,b.default_value
 FROM actors e JOIN settings b ON b.entity_type=e.entity_type AND b.privilege=ANY(e.privileges)
), stored AS MATERIALIZED (
 SELECT k.id,f.fact_id,f.value
 FROM (SELECT r.id,array_agg(DISTINCT r.fact_id) AS facts FROM requested r GROUP BY r.id) k
 CROSS JOIN LATERAL (SELECT f.fact_id,f.value FROM entity_fact f
  WHERE f.entity_id=k.id AND f.fact_id=ANY(k.facts) OFFSET 0) f
), platform AS MATERIALIZED (
 -- Resolve the shared target once for roles and the privilege demands.
 SELECT p.actor,platform_id() AS id
 FROM (SELECT sqlc.narg(platform_actor)::uuid AS actor) p WHERE p.actor IS NOT NULL
)
SELECT e.id AS owner,e.path::text[] AS path,e.value_kind,
 COALESCE((f.value).kind::text,'')::text AS stored_kind,
 COALESCE((f.value).boolean_value,false)::boolean AS stored_boolean,
 COALESCE((f.value).number_value::text,'')::text AS stored_number,
 COALESCE((f.value).string_value,'')::text AS stored_text,
 COALESCE((e.default_value).kind::text,'')::text AS default_kind,
 COALESCE((e.default_value).boolean_value,false)::boolean AS default_boolean,
 COALESCE((e.default_value).number_value::text,'')::text AS default_number,
 COALESCE((e.default_value).string_value,'')::text AS default_text,
 NULL::text[] AS platform_roles,NULL::text[] AS platform_privileges
FROM requested e LEFT JOIN stored f ON f.id=e.id AND f.fact_id=e.fact_id
UNION ALL
-- A Viewer selecting platform access already reads this row.
SELECT p.actor,'{}'::text[],'string'::public.authz_value_kind,'',false,'','','',false,'','',
 ARRAY(SELECT c.role::text FROM credential c WHERE c.actor_id=p.actor AND c.resource_id=p.id
  AND (c.expires_at IS NULL OR c.expires_at>now()) ORDER BY 1)::text[],
 ARRAY(SELECT v.privilege::text FROM authz_evaluate(ARRAY(SELECT ROW(p.id,r)::public.authz_demand
  FROM unnest(enum_range(NULL::public.authz_privilege)) r),false) v(target,privilege,allowed,proofs) WHERE v.allowed ORDER BY 1)::text[]
FROM platform p;

-- name: NotificationPreferencePurposes :many
-- The purposes a patch names, by their key.
SELECT id,name,options FROM attribute_type WHERE namespace='core' AND name=ANY(sqlc.arg(names)::text[]) AND kind='notification';

-- name: UpsertNotificationPreferences :exec
-- A first choice inherits the purpose's defaults. Conflicting writes change only the supplied channels.
INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
SELECT sqlc.arg(user_id)::uuid,edit.key::uuid,
 COALESCE((edit.value#>>'{channels,inapp}')::boolean,(edit.value#>>'{defaults,inapp}')::boolean,false),
 COALESCE((edit.value#>>'{channels,email}')::boolean,(edit.value#>>'{defaults,email}')::boolean,false),
 COALESCE((edit.value#>>'{channels,push}')::boolean,(edit.value#>>'{defaults,push}')::boolean,false)
FROM jsonb_each(sqlc.arg(patch)::jsonb) edit
ORDER BY edit.key::uuid
ON CONFLICT (user_id,purpose_id) DO UPDATE SET
 in_app=COALESCE((sqlc.arg(patch)::jsonb#>>ARRAY[excluded.purpose_id::text,'channels','inapp'])::boolean,notification_preference.in_app),
 email=COALESCE((sqlc.arg(patch)::jsonb#>>ARRAY[excluded.purpose_id::text,'channels','email'])::boolean,notification_preference.email),
 push=COALESCE((sqlc.arg(patch)::jsonb#>>ARRAY[excluded.purpose_id::text,'channels','push'])::boolean,notification_preference.push);

-- name: DeleteDefaultNotificationPreferences :exec
DELETE FROM notification_preference n USING jsonb_each(sqlc.arg(patch)::jsonb) edit
WHERE n.user_id=sqlc.arg(user_id)::uuid AND n.purpose_id=edit.key::uuid
 AND n.in_app=COALESCE((edit.value#>>'{defaults,inapp}')::boolean,false)
 AND n.email=COALESCE((edit.value#>>'{defaults,email}')::boolean,false)
 AND n.push=COALESCE((edit.value#>>'{defaults,push}')::boolean,false);
