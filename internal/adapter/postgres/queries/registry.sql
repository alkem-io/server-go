-- Runtime registry declarations, compiled after migration verification.

-- name: LoadRegistryAttributeTypes :many
SELECT
    id,
    namespace,
    name,
    kind::text AS kind,
    (CASE WHEN kind='notification' THEN options END)::jsonb AS notification_options,
    governs,
    COALESCE(options->>'handler', '')::text AS handler,
    value_schema,
    (options->'input_schema_ref')::jsonb AS input_schema_ref
FROM attribute_type
ORDER BY namespace COLLATE "C", name COLLATE "C";

-- name: LoadRegistryDirectReadRule :one
SELECT o.privilege::public.authz_privilege AS privilege
FROM entity_type_config cfg CROSS JOIN unnest(cfg.read_can_rules) r(kind,name,any_of,all_of,contexts)
CROSS JOIN unnest(r.all_of) o(resource,privilege)
WHERE cfg.entity_type=sqlc.arg(entity_type) AND r.name=sqlc.arg(rule_name)::public.authz_read_action
 AND sqlc.arg(rule_context)::public.authz_read_context=ANY(r.contexts) AND o.resource=sqlc.arg(resource)::public.authz_read_resource
 AND r.kind IS NULL AND COALESCE(cardinality(r.any_of),0)=0 AND cardinality(r.all_of)=1;

-- name: LoadRegistryTypeOptions :many
-- child_types are the types declared below the type (entity_type_allowed_hierarchy).
SELECT entity_type,is_actor,(is_actor AND principal_capable)::boolean AS invitee,options,admin_list_privilege,
 (CASE WHEN entity_type::text=ANY(sqlc.arg(field_policy_types)::text[]) THEN read_meta_fields END)::text[] AS read_meta_fields,
 ''::text AS field,''::text AS privilege,
 ((options#>'{messaging,matrix_space}'='true'::jsonb) IS TRUE)::boolean AS matrix_space,
 EXISTS(SELECT FROM credential_allowed_role r WHERE r.resource_type=c.entity_type AND r.acts_for)::boolean AS can_lend,
 ARRAY(SELECT h.child_type::text FROM entity_type_allowed_hierarchy h WHERE h.parent_type=c.entity_type)::text[] AS child_types
FROM entity_type_config c
UNION ALL
SELECT c.entity_type,c.is_actor,false,NULL,NULL,NULL,r.field::text,r.privilege::text,
 ((c.options#>'{messaging,matrix_space}'='true'::jsonb) IS TRUE)::boolean,false,NULL
FROM entity_type_config c CROSS JOIN unnest(c.read_field_privileges) r(field,privilege)
WHERE c.entity_type::text=ANY(sqlc.arg(field_policy_types)::text[])
 OR (c.options#>'{messaging,matrix_space}'='true'::jsonb AND r.field IN ('displayName','tagline','avatar'));

-- name: LoadRegistryOutboxKinds :many
SELECT
    (namespace || '.' || name)::text AS kind,
    options
FROM attribute_type
WHERE kind = 'outbox'
ORDER BY namespace, name;

-- name: OIDCClientDeclarations :many
-- Declared OIDC clients: one setting row per fixed client_id; the declaration is the row's
-- options document, never an entity-settable value; its consent_ref names an 'oidc.consent' rule row (NULL = undeclared).
SELECT c.name, c.options, r.options AS consent
FROM attribute_type c
LEFT JOIN attribute_type r ON r.kind = 'setting' AND r.namespace = 'oidc.consent' AND r.name = c.options->>'consent_ref'
WHERE c.kind = 'setting' AND c.namespace = 'oidc.client'
ORDER BY c.name COLLATE "C";

-- name: LoadRegistryFileStagingGrace :one
SELECT file_staging_grace_seconds AS seconds
FROM entity_type_config WHERE entity_type='platform';

-- name: LoadFileProcessingPolicy :one
SELECT COALESCE(options->'file_processing','null'::jsonb)::jsonb AS processing
FROM entity_type_config WHERE entity_type='platform';

-- name: LoadMetaDefinitions :many
-- Profile keys come from storage. Field aliases below carry the existing read policy onto those keys.
-- An owner type can override an extension's tier without changing it for other owners. Extension keys are core.* names.
WITH owner_tiers AS MATERIALIZED (
 SELECT c.entity_type,p.field::text AS field,p.privilege::text AS privilege
 FROM entity_type_config c CROSS JOIN unnest(c.read_field_privileges) p
 WHERE p.field::text LIKE 'core.%'
)
SELECT c.entity_type::text AS entity_type,(t.namespace||'.'||t.name)::text AS key,t.kind::text AS kind,
 COALESCE(l.privilege,t.read_privilege::text,'READ')::text AS tier,t.value_schema,
 t.id AS attribute_id,t.namespace,t.name,COALESCE(t.options->>'mode','')::text AS mode
FROM entity_type_config c JOIN attribute_type t ON t.kind IN ('section','choice_set','link_role')
 AND (cardinality(t.allowed_entity_types)=0 OR c.entity_type=ANY(t.allowed_entity_types)) AND (t.kind<>'link_role' OR (t.link_behavior).user_visible)
LEFT JOIN owner_tiers l ON l.entity_type=c.entity_type AND l.field=t.namespace||'.'||t.name
UNION ALL
SELECT c.entity_type::text,l.path,'profile',COALESCE(d.privilege,
 CASE WHEN l.fields[cardinality(l.fields)]=ANY(c.read_meta_fields::text[]) THEN 'READ_META' ELSE 'READ' END)::text,NULL::jsonb,'00000000-0000-0000-0000-000000000000'::uuid,''::text,''::text,''::text
FROM entity_type_config c CROSS JOIN (VALUES ('display_name','{displayName}'::text[]),('tagline','{tagline}'),('description','{description}'),
 ('location.country','{location.country,location}'),('location.city','{location.city,location}'),
 ('location.addressLine1','{location.addressLine1,location}'),('location.addressLine2','{location.addressLine2,location}'),
 ('location.stateOrProvince','{location.stateOrProvince,location}'),('location.postalCode','{location.postalCode,location}'),
 ('location.lat','{location.lat,location.geoLocation.latitude,location.geoLocation,location}'),
 ('location.lng','{location.lng,location.geoLocation.longitude,location.geoLocation,location}')) l(path,fields)
LEFT JOIN LATERAL (SELECT p.privilege::text FROM unnest(c.read_field_privileges) p JOIN unnest(l.fields) WITH ORDINALITY f(field,o)
 ON p.field::text=f.field ORDER BY f.o LIMIT 1) d ON true
WHERE c.requires_profile
UNION ALL
SELECT c.entity_type::text,a.slot||f.suffix,f.kind,COALESCE(policy.privilege,'READ_META'),NULL::jsonb,'00000000-0000-0000-0000-000000000000'::uuid,''::text,''::text,''::text
FROM entity_type_config c
CROSS JOIN unnest(sqlc.arg(profile_slots)::text[]) a(slot)
CROSS JOIN (VALUES ('_file_id','file_id',NULL::text),('_alt','profile','alt'),('_aspect_ratio','image_ratio','aspectRatio')) f(suffix,kind,leaf)
LEFT JOIN LATERAL (
 SELECT p.privilege::text FROM unnest(c.read_field_privileges) p
 WHERE split_part(p.field::text,'.',2)=f.leaf
 AND lower(split_part(p.field::text,'.',1))=replace(a.slot,'_','')
 LIMIT 1
) policy ON true
WHERE c.requires_profile
UNION ALL
SELECT c.entity_type::text,'links','typed_links',r.privilege::text,NULL::jsonb,
 '00000000-0000-0000-0000-000000000000'::uuid,''::text,''::text,''::text
FROM entity_type_config c CROSS JOIN unnest(c.read_field_privileges) r(field,privilege)
WHERE r.field='links'
ORDER BY 1,2;
