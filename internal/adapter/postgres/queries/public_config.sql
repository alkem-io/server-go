-- name: LoadPublicConfig :many
-- Public catalogue pointers and the imported platform iframe allowlist.
SELECT e.id AS platform_id,
 (settings.value->'iframe_allowlist')::jsonb AS iframe_allowlist,entitlement_catalog() AS entitlement_catalog,
 (c.options->'visual_constraints')::jsonb AS visual_constraints,
 f.id AS forum_space,rc.id AS releases_category,m.entity_id AS guidance_virtual_contributor,
 ''::text AS activity_kind,''::text AS notification_kind,NULL::jsonb AS payload_schema,NULL::jsonb AS notification_options,
 NULL::text AS capability_value,NULL::text AS capability_description,NULL::jsonb AS capability_settings,
 NULL::text AS capability_set,NULL::int AS capability_order,
 COALESCE(settings.value->'notificationEmailBlacklist','[]'::jsonb)::jsonb AS notification_email_blacklist,
 bucket.default_allowed_mime AS storage_allowed_mime,
 (bucket.options#>>'{storage,default_bucket,max_file_size}')::bigint AS storage_max_file_size
FROM entity e JOIN entity_type_config c ON c.entity_type=e.entity_type
JOIN entity_type_config bucket ON bucket.entity_type='user'
JOIN attribute_type t ON t.namespace='core' AND t.name='platform_settings' AND t.kind='setting'
JOIN entity_attribute settings ON settings.entity_id=e.id AND settings.attribute_type_id=t.id
LEFT JOIN entity f ON f.parent_id=e.id AND f.entity_type=(SELECT 'forum'::public.authz_entity_type)
LEFT JOIN entity rc ON rc.parent_id=f.id AND rc.entity_type='forum_category' AND rc.handle='releases'
LEFT JOIN entity_marker m ON m.name='CHAT_GUIDANCE'
WHERE e.id=platform_id()
UNION ALL
SELECT NULL,NULL,NULL,NULL,NULL,NULL,NULL,
 CASE WHEN a.kind='outbox' THEN a.options#>>'{activity,legacy_kind}' ELSE '' END,
 CASE WHEN a.kind='notification' THEN a.name ELSE '' END,a.value_schema,
 CASE WHEN a.kind='notification' THEN a.options END,NULL,NULL,NULL,NULL,NULL,NULL,NULL,0::bigint
FROM attribute_type a
WHERE a.kind IN ('outbox','notification') AND
 (a.kind='notification' OR a.options#>>'{activity,legacy_kind}' IS NOT NULL
  AND (a.options->'bindings' ? 'activity' OR a.options->'pending_capabilities' ? 'activity'))
UNION ALL
SELECT NULL,NULL,NULL,NULL,NULL,NULL,NULL,'','',NULL,NULL,vv.value,vv.description,vv.settings,v.name,vv.sort_order,NULL,NULL,0::bigint
FROM choice_set v JOIN choice vv ON vv.choice_set_id=v.id
JOIN attribute_type a ON a.id=v.attribute_type_id
WHERE a.namespace='core' AND a.name='assistant_capabilities' AND a.kind='choice_set' AND v.owner_entity_id IS NULL
ORDER BY capability_set,capability_order,capability_value;

-- name: ReadPublicAIEngines :many
SELECT name, enabled, capabilities,
 COALESCE(capabilities->>'display_name','')::text AS display_name,
 COALESCE(capabilities->'model_card','null'::jsonb)::jsonb AS model_card
FROM ai_engine ORDER BY name;
