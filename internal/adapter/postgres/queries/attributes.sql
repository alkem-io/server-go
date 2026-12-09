-- name: AttributeDeclarations :many
-- Each requested attribute row as seen from the owner: a value attribute (section/setting, not a fact) that applies.
SELECT n::integer AS position,
 COALESCE(a.kind IN ('section','setting') AND a.governs='value' AND a.authz_fact_name IS NULL
  AND public.attribute_applies(a,e.entity_type,NULL),false)::boolean AS applicable,
 (a.value_schema IS NOT NULL)::boolean AS has_schema,COALESCE(a.options ? 'storage',false)::boolean AS storage,
 COALESCE(a.options#>>'{privileges,write}','UPDATE')::text AS write_privilege
FROM unnest(sqlc.arg(namespaces)::text[]) WITH ORDINALITY AS r(namespace,n) JOIN unnest(sqlc.arg(names)::text[]) WITH ORDINALITY AS m(name,n) USING(n)
JOIN entity e ON e.id=sqlc.arg(owner)::uuid
LEFT JOIN attribute_type a ON a.namespace=r.namespace AND a.name=m.name
ORDER BY n;

-- name: UpsertEntityAttributes :exec
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
SELECT sqlc.arg(id)::uuid,a.id,v.value,sqlc.arg(author)::uuid
FROM unnest(sqlc.arg(namespaces)::text[]) WITH ORDINALITY AS r(namespace,n) JOIN unnest(sqlc.arg(names)::text[]) WITH ORDINALITY AS m(name,n) USING(n)
JOIN unnest(sqlc.arg(attribute_values)::jsonb[]) WITH ORDINALITY AS v(value,n) USING(n)
JOIN (
 SELECT id,namespace,name FROM attribute_type
 WHERE namespace=ANY(sqlc.arg(namespaces)::text[]) AND name=ANY(sqlc.arg(names)::text[]) OFFSET 0
) a ON a.namespace=r.namespace AND a.name=m.name
ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=EXCLUDED.value,updated_by=EXCLUDED.updated_by,updated_at=now();
