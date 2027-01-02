-- name: StandaloneDraft :one
SELECT space.id AS space,d.doc_type
FROM document d JOIN entity e ON e.id=d.id JOIN entity space ON space.id=e.parent_id AND space.entity_type='space'
WHERE d.id=sqlc.arg(draft)::uuid AND d.role='standalone' AND d.draft_expires_at>statement_timestamp();

-- name: AdoptPostDraft :one
-- Recheck the draft state in the write. The document_draft marker follows the expiry column.
WITH adopted AS (
 UPDATE document d SET role=sqlc.arg(role)::text,draft_expires_at=NULL,updated_at=now()
 FROM entity e, entity target JOIN post p ON p.id=target.id
 LEFT JOIN entity_fact framing ON framing.entity_id=p.id AND framing.fact_id='board_framing'
 WHERE d.id=sqlc.arg(draft)::uuid AND e.id=d.id AND e.parent_id=sqlc.arg(space)::uuid
  AND target.id=sqlc.arg(post)::uuid AND entity_space(target.id)=e.parent_id
  AND COALESCE((framing.value).string_value,p.content_kind::text)=sqlc.arg(post_kind)::authz_entity_kind::text
  AND target.authoring_scope_id IS NOT DISTINCT FROM e.authoring_scope_id
  AND d.role='standalone' AND d.draft_expires_at>statement_timestamp()
  AND NOT EXISTS(SELECT FROM entity child CROSS JOIN LATERAL (
   SELECT FROM document slot WHERE slot.id=child.id AND slot.role=sqlc.arg(role)::text OFFSET 0
  ) slot WHERE child.parent_id=target.id)
 RETURNING d.id
), moved AS (
 UPDATE entity e SET parent_id=sqlc.arg(post)::uuid,updated_at=now()
 FROM adopted WHERE e.id=adopted.id AND e.parent_id=sqlc.arg(space)::uuid
 RETURNING e.id
), origin AS (
 DELETE FROM entity_attribute a USING moved
 WHERE a.entity_id=moved.id AND a.attribute_type_id=(
  SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='office_draft_origin'
 )
 RETURNING a.value
)
SELECT COALESCE((SELECT value#>>'{}' FROM origin),'')::text AS origin FROM moved;

-- name: PostDocumentSlots :many
SELECT COALESCE(slot.id,p.id)::uuid AS id,COALESCE(slot.role,'')::text AS role,COALESCE(slot.doc_type::text,'')::text AS doc_type,
 (slot.id IS NOT NULL)::boolean AS has_document,
 -- a post without a slot has no doc_type, and document_engine refuses NULL (AKP03): only a present slot is asked
 (CASE WHEN slot.id IS NULL THEN false ELSE public.document_engine(slot.doc_type)='yjs' AND slot.content_file_id IS NOT NULL END)::boolean AS staged
FROM post p LEFT JOIN LATERAL (
 SELECT d.id,d.role,d.doc_type,d.content_file_id FROM document d JOIN entity e ON e.id=d.id
 WHERE e.parent_id=p.id AND d.role=ANY(sqlc.arg(roles)::text[])
) slot ON true WHERE p.id=sqlc.arg(post)::uuid
ORDER BY slot.role,slot.id;

-- name: PostDocumentFileMove :many
-- Entity-owned buckets travel with their entities. Find the owned files whose nearest bucket changed after reparenting.
SELECT f.id,f.bucket_id,f.size,b.entity_id AS destination
FROM entity_subtree(sqlc.arg(post)::uuid) tree JOIN file f ON f.owner_entity_id=tree.id
LEFT JOIN storage_bucket b ON b.entity_id=entity_bucket(f.owner_entity_id)
WHERE f.bucket_id IS DISTINCT FROM b.entity_id
ORDER BY f.id;

-- name: MovePostDocumentFileRows :many
UPDATE file f SET bucket_id=m.destination
FROM (
 SELECT input.id,(sqlc.arg(source_buckets)::uuid[])[input.ordinal] AS source,
  (sqlc.arg(destinations)::uuid[])[input.ordinal] AS destination
 FROM unnest(sqlc.arg(files)::uuid[]) WITH ORDINALITY AS input(id,ordinal)
) m
WHERE f.id=m.id AND f.bucket_id=m.source
RETURNING f.id;
