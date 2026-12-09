-- name: DeleteDocumentAttestations :many
-- A deleted document's attestations go with it, as legacy deleteMemo deletes its signing attempts first (memo.service.ts:265), and
-- answer the signed copies their RESTRICT held, wherever they lie.
WITH gone AS (DELETE FROM attestation WHERE subject_entity_id=sqlc.arg(id)::uuid RETURNING payload_file_id)
SELECT payload_file_id::uuid FROM gone WHERE payload_file_id IS NOT NULL;

-- name: ClearDocumentContent :exec
-- The document's own rows that are content, not identity: its facts, attributes, profile, the
-- credentials held on it and its ownership of files.
WITH facts AS (DELETE FROM entity_fact WHERE entity_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1),
attributes AS (DELETE FROM entity_attribute WHERE entity_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1),
profiles AS (DELETE FROM profile WHERE entity_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1),
credentials AS (DELETE FROM credential WHERE resource_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1),
refs AS (UPDATE file SET owner_entity_id=NULL WHERE owner_entity_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1)
SELECT (SELECT count(*) FROM facts)+(SELECT count(*) FROM attributes)+(SELECT count(*) FROM profiles)
 +(SELECT count(*) FROM credentials)+(SELECT count(*) FROM refs);

-- name: TombstoneDocument :one
-- The entity keeps its identity and attribution and becomes a tombstone (no handle); the document row's deferred key to the
-- former type is gone before commit.
UPDATE entity SET entity_type='tombstone',handle=NULL,updated_at=now() WHERE id=sqlc.arg(id)::uuid AND entity_type='document'
RETURNING parent_id;

-- name: DeleteDocumentRow :one
-- The draft sweep tests expiry and inactivity on the DELETE itself. A direct delete has no TTL predicate.
-- The live lock predicate belongs on the DELETE. Re-capture supersedes the old body identity.
WITH removed AS (
 DELETE FROM document d WHERE d.id=sqlc.arg(id)::uuid
  AND (sqlc.arg(superseded)::boolean OR (d.wopi_lock IS NOT NULL AND d.wopi_lock_expires_at>statement_timestamp()) IS NOT TRUE)
  AND (NOT sqlc.arg(expired_only)::boolean OR (d.draft_expires_at<statement_timestamp()
   AND d.updated_at<statement_timestamp()-sqlc.narg(draft_ttl)::interval))
 RETURNING d.content_file_id,d.preview_file_id
)
SELECT content_file_id,preview_file_id,true::boolean AS removed FROM removed
UNION ALL
SELECT NULL::uuid,NULL::uuid,false::boolean FROM document d WHERE d.id=sqlc.arg(id)::uuid
 AND NOT sqlc.arg(expired_only)::boolean AND NOT EXISTS(SELECT FROM removed);

-- name: DocumentFileIDs :many
-- Retiring document rows and ownership are already cleared. A surviving preview keeps its file and tokens.
-- Preview-only files selected for deletion need only token detachment.
WITH owners AS MATERIALIZED (
 SELECT d.id,(sqlc.arg(contents)::uuid[])[d.n] AS content,(sqlc.arg(previews)::uuid[])[d.n] AS preview
 FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY d(id,n)
), candidates AS MATERIALIZED (
 SELECT f.id,f.bucket_id,f.owner_entity_id FROM file f
 WHERE f.bucket_id=ANY(sqlc.arg(ids)::uuid[]) OR f.id=ANY(sqlc.arg(contents)::uuid[]||sqlc.arg(previews)::uuid[])
), matches AS (
 SELECT f.id,false AS preview_only FROM candidates f JOIN owners d ON d.id=f.bucket_id
 WHERE f.id IS DISTINCT FROM d.preview
 UNION ALL
 SELECT f.id,false FROM candidates f JOIN owners d ON d.content=f.id WHERE f.id IS DISTINCT FROM d.preview
 UNION ALL
 SELECT f.id,true FROM candidates f WHERE f.id=ANY(sqlc.arg(previews)::uuid[]) AND f.owner_entity_id IS NULL
 UNION ALL
 SELECT copies.id,false FROM unnest(sqlc.arg(signed_copies)::uuid[]) copies(id)
), targets AS MATERIALIZED (
 SELECT id,bool_and(preview_only)::boolean AS preview_only FROM matches GROUP BY id
)
SELECT t.id,t.preview_only FROM targets t
WHERE t.id NOT IN (
 SELECT p.preview_file_id FROM (SELECT array_agg(id) AS ids FROM targets) requested
 CROSS JOIN LATERAL (
  SELECT DISTINCT d.preview_file_id FROM document d WHERE d.preview_file_id=ANY(requested.ids)
  ORDER BY d.preview_file_id LIMIT cardinality(requested.ids)
 ) p
);

-- name: DeleteDocumentFiles :exec
-- Delete the files selected for detachment and the retiring buckets once empty.
WITH files AS (DELETE FROM file WHERE id=ANY(sqlc.arg(files)::uuid[]) RETURNING id)
DELETE FROM storage_bucket b WHERE b.entity_id=ANY(sqlc.arg(ids)::uuid[])
 AND NOT EXISTS(SELECT FROM file f WHERE f.bucket_id=b.entity_id AND NOT EXISTS(SELECT FROM files d WHERE d.id=f.id));

-- name: ExpiredDrafts :many
-- The draft sweep's candidates: drafts past their expiry AND not updated for a whole documents/draft_ttl
-- (the grace), in expiry order, a page at a time; DeleteDocumentRow checks eligibility again at removal time.
SELECT d.id FROM document d
WHERE d.draft_expires_at<now() AND d.updated_at<now()-sqlc.arg(draft_ttl)::interval
ORDER BY d.draft_expires_at,d.id LIMIT 100;
