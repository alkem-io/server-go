-- name: FileStorageTargets :many
SELECT * FROM storage_target WHERE enabled ORDER BY CASE WHEN NOT sqlc.arg(name_order)::boolean THEN priority END,name;

-- name: ClaimBlobReplicas :many
-- Exclude cooling targets before applying the batch limit. Targets ready to half-open contribute at most one probe.
-- The enabled targets come from the caller, read through FileStorageTargets, the one complete read of storage_target.
WITH due AS NOT MATERIALIZED (
 SELECT r.content_hash,r.target,r.updated_at FROM blob_replica r
 JOIN blob b ON b.content_hash=r.content_hash
 WHERE r.target=ANY(sqlc.arg(enabled)::text[]) AND b.committed
  AND r.state IN ('pending','failed') AND r.attempts<8
  AND (r.attempts=0 OR r.updated_at<=now()-make_interval(mins=>power(2,r.attempts)::integer))
  AND EXISTS(SELECT FROM blob_replica s
   WHERE s.content_hash=r.content_hash AND s.state='present' AND s.target=ANY(sqlc.arg(enabled)::text[]))
), regular AS (
 SELECT d.* FROM due d WHERE NOT(d.target=ANY(COALESCE(sqlc.arg(cooling)::text[],'{}')))
  AND NOT(d.target=ANY(COALESCE(sqlc.arg(probes)::text[],'{}')))
 ORDER BY d.updated_at,d.content_hash,d.target LIMIT sqlc.arg(batch_size)
), half_open AS (
 SELECT p.* FROM unnest(sqlc.arg(probes)::text[]) AS candidate(target)
 CROSS JOIN LATERAL (SELECT d.* FROM due d WHERE d.target=candidate.target
  ORDER BY d.updated_at,d.content_hash LIMIT 1) p
)
SELECT candidates.content_hash,candidates.target
FROM (SELECT * FROM regular UNION ALL SELECT * FROM half_open) candidates
ORDER BY candidates.updated_at,candidates.content_hash,candidates.target LIMIT sqlc.arg(batch_size);

-- name: StartBlobReplicaWork :one
-- The start stamps the row, so the backoff holds off a second worker; the attempt itself is recorded when the destination put
-- starts (StartBlobReplicaPut). No claim lock: two workers that still start
-- the same row both write the same bytes under the same name, which is harmless.
-- The targets of the blob's replicas are read by name and checked for enabled after (DownloadFile says why the two steps).
WITH named_targets AS MATERIALIZED (
 SELECT st.name,st.priority,st.enabled FROM storage_target st WHERE st.name=ANY(ARRAY(
  SELECT s.target FROM blob_replica s WHERE s.content_hash=sqlc.arg(hash)))
)
UPDATE blob_replica r SET updated_at=now()
FROM blob b, named_targets t
WHERE r.content_hash=sqlc.arg(hash) AND r.target=sqlc.arg(target) AND b.content_hash=r.content_hash AND t.name=r.target
  AND t.enabled AND b.committed
  AND r.state IN ('pending','failed') AND r.attempts<8
  AND (r.attempts=0 OR r.updated_at<=now()-make_interval(mins=>power(2,r.attempts)::integer))
RETURNING b.name,b.size,
  -- the enabled targets holding the blob, by the names of its present replicas
  ARRAY(SELECT st.name FROM named_targets st WHERE st.enabled AND st.name=ANY(ARRAY(SELECT s.target FROM blob_replica s
   WHERE s.content_hash=r.content_hash AND s.state='present')) ORDER BY st.priority,st.name)::text[] AS sources,
  r.attempts;

-- name: ConfirmBlobReplica :execrows
UPDATE blob_replica SET state='present',updated_at=now()
WHERE content_hash=sqlc.arg(hash) AND target=sqlc.arg(target);

-- name: FailBlobReplica :exec
-- A failure never undoes another worker's confirmation: only a pending or failed row records it.
UPDATE blob_replica SET state='failed',updated_at=now()
WHERE content_hash=sqlc.arg(hash) AND target=sqlc.arg(target) AND state IN ('pending','failed');

-- name: ScanReplicaGapWindow :many
-- Read each blob key range once and collect coverage for the enabled target keys.
WITH page AS MATERIALIZED (
 SELECT b.content_hash,b.committed FROM blob b WHERE b.content_hash>=sqlc.arg(start_hash)::bytea
 ORDER BY b.content_hash LIMIT sqlc.arg(window_size)
), covered AS MATERIALIZED (
 SELECT r.content_hash,array_agg(r.target)::text[] AS targets FROM blob_replica r
 WHERE r.content_hash=ANY(ARRAY(SELECT p.content_hash FROM page p WHERE p.committed))
  AND r.target=ANY(sqlc.arg(targets)::text[])
 GROUP BY r.content_hash
)
SELECT p.content_hash,p.committed,COALESCE(c.targets,'{}')::text[] AS covered
FROM page p LEFT JOIN covered c USING(content_hash)
ORDER BY p.content_hash;

-- name: RepairReplicaGaps :execrows
INSERT INTO blob_replica(content_hash,target)
SELECT r.content_hash,r.target FROM ROWS FROM (unnest(sqlc.arg(hashes)::bytea[]),unnest(sqlc.arg(targets)::text[])) r(content_hash,target)
ON CONFLICT DO NOTHING;

-- name: ReplicaTargetStates :many
WITH work AS MATERIALIZED (
 SELECT r.content_hash,r.target,r.attempts,r.updated_at FROM blob_replica r
 WHERE r.target=ANY(sqlc.arg(targets)::text[]) AND r.state IN ('pending','failed')
), committed AS MATERIALIZED (
 SELECT b.content_hash FROM (SELECT DISTINCT w.content_hash FROM work w) keys
 CROSS JOIN LATERAL (SELECT b.content_hash FROM blob b WHERE b.content_hash=keys.content_hash AND b.committed OFFSET 0) b
)
SELECT s.target,
 count(s.attempts) FILTER (WHERE s.attempts<8)::bigint AS pending,
 COALESCE(EXTRACT(EPOCH FROM now()-min(s.updated_at) FILTER (WHERE s.attempts<8)),0)::float8 AS oldest_seconds,
 count(s.attempts) FILTER (WHERE s.attempts>=8)::bigint AS terminal
FROM (
 SELECT t.name::text AS target,NULL::integer AS attempts,NULL::timestamptz AS updated_at FROM unnest(sqlc.arg(targets)::text[]) t(name)
 UNION ALL
 SELECT w.target,w.attempts,w.updated_at FROM work w WHERE w.content_hash=ANY(ARRAY(SELECT b.content_hash FROM committed b))
) s GROUP BY s.target ORDER BY s.target;

-- name: SampleFileReplicaMetrics :one
-- The scraper observes the existing ledger. Pending counts blobs once, and the lag age excludes circuit-open targets.
-- A target's most recent present row is its last recorded verification. Missing rows also count against coverage.
WITH enabled AS (
 SELECT name FROM storage_target WHERE enabled
), replicas AS (
 SELECT r.content_hash,r.target,r.state,r.attempts,r.updated_at FROM blob_replica r JOIN enabled e ON e.name=r.target
), coverage AS (
 SELECT b.content_hash,
  bool_or(r.state IN ('pending','failed') AND r.attempts<8) AS pending,
  min(r.updated_at) FILTER (WHERE r.state IN ('pending','failed') AND r.attempts<8
   AND NOT(r.target=ANY(COALESCE(sqlc.arg(open_targets)::text[],'{}')))) AS oldest_work,
  count(r.content_hash) FILTER (WHERE r.state='present') AS present
 FROM blob b LEFT JOIN replicas r ON r.content_hash=b.content_hash
 WHERE b.committed GROUP BY b.content_hash
), verified AS (
 SELECT e.name,max(r.updated_at) FILTER (WHERE b.committed) AS newest
 FROM enabled e LEFT JOIN replicas r ON r.target=e.name AND r.state='present'
 LEFT JOIN blob b ON b.content_hash=r.content_hash GROUP BY e.name
)
SELECT count(*) FILTER (WHERE pending)::bigint AS pending,
 COALESCE(EXTRACT(EPOCH FROM now()-min(oldest_work)),0)::float8 AS oldest_pending_seconds,
 count(*) FILTER (WHERE present<(SELECT count(*) FROM enabled))::bigint AS under_replicated,
 (SELECT count(*) FROM verified WHERE newest IS NULL)::bigint AS never_verified,
 (SELECT COALESCE(EXTRACT(EPOCH FROM now()-min(newest)),0) FROM verified)::float8 AS last_success_age_seconds,
 (SELECT count(*) FROM blob_replica r JOIN blob b ON b.content_hash=r.content_hash
  WHERE b.committed AND r.state IN ('pending','failed') AND r.attempts>=8)::bigint AS terminal
FROM coverage;

-- name: DownloadFile :many
-- After the Core verdict, read the committed file, selected public filename and ordered read targets in one snapshot.
-- An exact cached-hash match needs neither byte-serving fields nor read targets. A deleted file is absent even if its blob stays.
-- The occurrence's public name. Its rows are exactly the carriers authz_file_occurrence counts,
-- a missing profile only leaving the name empty, so the two never disagree on whether an occurrence exists.
-- Each slot reads its own reference (file references contract): the profile's avatar, banner and card, the
-- document's preview, a gallery item, a plain attachment row, a room message's media, a document's content, a link's file
-- and an attestation's payload; the slots are the database names without _file_id, the same to the client.
WITH download AS MATERIALIZED (
 SELECT f.id,f.content_hash,f.mime,f.size,f.name,f.owner_entity_id,b.name AS blob_name,
  COALESCE((f.content_metadata->>'imageWidth')::int,0) AS image_width,COALESCE((f.content_metadata->>'imageHeight')::int,0) AS image_height
 FROM file f JOIN blob b ON b.content_hash=f.content_hash WHERE f.id=sqlc.arg(file) AND b.committed
), named_targets AS MATERIALIZED (
 -- The present replicas' targets are read by name and the enabled ones kept after: with t.enabled in this read, the
 -- (priority,name) index of enabled targets would serve the names by a skip scan of every enabled target (server-go#62).
 SELECT t.name,t.priority,t.enabled FROM storage_target t WHERE t.name=ANY(ARRAY(
  SELECT r.target FROM download d JOIN blob_replica r ON r.content_hash=d.content_hash
  WHERE d.content_hash IS DISTINCT FROM sqlc.narg(cached_hash)::bytea AND r.state='present'))
), read_targets AS MATERIALIZED (
 SELECT ARRAY(SELECT t.name FROM named_targets t WHERE t.enabled ORDER BY t.priority,t.name)::text[] AS names
 FROM download d WHERE d.content_hash IS DISTINCT FROM sqlc.narg(cached_hash)::bytea
)
SELECT f.content_hash,f.mime,
 CASE WHEN f.content_hash=sqlc.narg(cached_hash)::bytea THEN '' ELSE f.blob_name END::text AS blob_name,
 CASE WHEN f.content_hash=sqlc.narg(cached_hash)::bytea THEN 0 ELSE f.size END::bigint AS size,
 CASE WHEN f.content_hash=sqlc.narg(cached_hash)::bytea THEN '' ELSE f.name END::text AS original_name,
 COALESCE(o.name,'')::text AS name,COALESCE(o.extension,'')::text AS extension,
 COALESCE(o.detect_extension,false)::boolean AS detect_extension,(o.name IS NOT NULL)::boolean AS has_occurrence,
 t.names AS targets,f.image_width::int AS image_width,f.image_height::int AS image_height
FROM download f LEFT JOIN read_targets t ON true
LEFT JOIN LATERAL (
 SELECT ''::text AS name, ''::text AS extension, false AS detect_extension
 FROM profile sp WHERE sp.entity_id=sqlc.narg(owner)::uuid AND f.id=CASE sqlc.narg(slot)::text WHEN 'avatar' THEN sp.avatar_file_id
  WHEN 'banner' THEN sp.banner_file_id WHEN 'banner_wide' THEN sp.banner_wide_file_id WHEN 'card' THEN sp.card_file_id END
 UNION ALL
 SELECT '','',false FROM document d WHERE d.id=sqlc.narg(owner)::uuid AND d.preview_file_id=f.id AND sqlc.narg(slot)::text='preview'
 UNION ALL
 SELECT COALESCE(g.display_name,''),'',false FROM gallery_item g
 WHERE g.owner_entity_id=sqlc.narg(owner)::uuid AND g.file_id=f.id AND sqlc.narg(slot)::text='gallery'
 UNION ALL
 SELECT '','',false WHERE f.owner_entity_id=sqlc.narg(owner)::uuid AND sqlc.narg(slot)::text='attachment'
 UNION ALL
 SELECT '','',false FROM message m WHERE m.scope_id=sqlc.narg(owner)::uuid AND m.media_file_id=f.id AND sqlc.narg(slot)::text='media'
 UNION ALL
 SELECT CASE WHEN public.document_engine(d.doc_type)='wopi' THEN COALESCE(p.display_name,'') ELSE '' END,
  COALESCE(c.options#>>ARRAY['document_types',d.doc_type::text,'extensions_by_mime',f.mime],''),public.document_engine(d.doc_type)='wopi'
 FROM document d LEFT JOIN profile p ON p.entity_id=d.id
 JOIN entity_type_config c ON c.entity_type='document'
 WHERE d.content_file_id=f.id AND d.id=sqlc.narg(owner)::uuid AND sqlc.narg(slot)::text='content'
 UNION ALL
 SELECT COALESCE(l.title,''),'',true FROM link l WHERE l.file_id=f.id AND l.owner_entity_id=sqlc.narg(owner)::uuid AND sqlc.narg(slot)::text='link'
 UNION ALL
 SELECT COALESCE(p.display_name,''),'.pdf',false FROM attestation a LEFT JOIN profile p ON p.entity_id=a.subject_entity_id
 WHERE a.payload_file_id=f.id AND a.subject_entity_id=sqlc.narg(owner)::uuid AND sqlc.narg(slot)::text='payload'
 LIMIT 2
) o ON true;

-- name: BlobReadTargets :many
-- The present replicas' targets are read by name and the enabled ones kept after (DownloadFile says why the two steps).
WITH named_targets AS MATERIALIZED (
 SELECT t.name,t.priority,t.enabled FROM storage_target t WHERE t.name=ANY(ARRAY(
  SELECT r.target FROM blob_replica r WHERE r.content_hash=sqlc.arg(hash) AND r.state='present'))
)
SELECT t.name AS target FROM named_targets t WHERE t.enabled ORDER BY t.priority,t.name;

-- name: CachedFileBlobs :many
SELECT name,content_hash FROM blob WHERE name=ANY(sqlc.arg(names)::text[]);

-- name: PrepareFileBlob :one
-- Keep the stored name when the same content is published again, including a concurrent insert. A prepare restarts an
-- uncommitted blob's age, so the aborted-upload removal never takes a blob an upload in its staging grace may commit.
WITH targets AS MATERIALIZED (
 SELECT ARRAY(SELECT t.name FROM storage_target t WHERE t.enabled ORDER BY t.priority,t.name)::text[] AS names
), prepared AS (
 INSERT INTO blob(content_hash,name,size) VALUES(sqlc.arg(hash),sqlc.arg(name),sqlc.arg(size))
 ON CONFLICT(content_hash) DO UPDATE SET name=blob.name,created_at=CASE WHEN blob.committed THEN blob.created_at ELSE now() END
 RETURNING content_hash,name
), ledger AS (
 INSERT INTO blob_replica(content_hash,target)
 SELECT p.content_hash,t.name FROM prepared p,targets,unnest(targets.names) t(name)
 ON CONFLICT(content_hash,target) DO NOTHING
)
SELECT p.name,t.names AS targets FROM prepared p CROSS JOIN targets t;

-- name: PublishedUpload :one
SELECT f.id,f.mime,f.size,f.content_hash
FROM file f JOIN entity owner ON owner.id=sqlc.arg(owner)::uuid
WHERE f.id=sqlc.arg(file)::uuid AND f.created_by=sqlc.arg(created_by)::uuid
 AND f.bucket_id=sqlc.arg(bucket)::uuid AND f.bucket_id=entity_bucket(owner.id);

-- name: FileUploadQuota :one
SELECT b.quota_bytes,
 CASE WHEN b.quota_bytes IS NOT NULL THEN (SELECT COALESCE(sum(f.size),0) FROM file f WHERE f.bucket_id=b.entity_id)
 ELSE 0 END::bigint AS used_bytes
FROM storage_bucket b JOIN entity owner ON owner.id=sqlc.arg(owner)::uuid
WHERE b.entity_id=sqlc.arg(bucket)::uuid AND b.entity_id=entity_bucket(owner.id);

-- name: InsertUploadedFile :one
INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
VALUES(sqlc.arg(file)::uuid,sqlc.arg(bucket),sqlc.arg(hash),sqlc.arg(mime),sqlc.arg(size),sqlc.arg(name),sqlc.arg(metadata)::jsonb,sqlc.arg(created_by)::uuid)
ON CONFLICT(id) DO NOTHING
RETURNING id;

-- name: CommitFileBlob :exec
WITH committed AS (
 UPDATE blob b SET committed=true WHERE b.content_hash=sqlc.arg(hash)::bytea RETURNING b.content_hash AS hash
)
UPDATE blob_replica r SET state='present',updated_at=now() FROM committed c
WHERE r.content_hash=c.hash AND r.target=sqlc.arg(target)::text;

-- name: AdmitFileStage :one
-- A stage is admitted within the staging grace. Admission restarts its uncommitted blob's age in the publication's
-- transaction, as a prepare does, so the aborted-upload removal waits for that transaction and then skips the blob (#414).
WITH grace AS MATERIALIZED (
 SELECT now()-make_interval(secs=>c.file_staging_grace_seconds) AS since FROM entity_type_config c WHERE c.entity_type='platform'
), touched AS (
 UPDATE blob b SET created_at=now() FROM grace
 WHERE b.content_hash=sqlc.arg(hash)::bytea AND NOT b.committed AND sqlc.arg(staged_at)::timestamptz>=grace.since
)
SELECT (sqlc.arg(staged_at)::timestamptz<grace.since)::boolean AS expired FROM grace;

-- name: StartBlobReplicaPut :execrows
-- Only a pending or failed replica below the attempt cap records another put.
UPDATE blob_replica SET attempts=attempts+1,updated_at=now()
WHERE content_hash=sqlc.arg(hash)::bytea AND target=sqlc.arg(target)::text AND state IN ('pending','failed') AND attempts<8;

-- name: FileBucketLimits :one
SELECT max_file_size,allowed_mime FROM storage_bucket WHERE entity_id=sqlc.arg(bucket);

-- name: FileBucketQuota :one
SELECT b.quota_bytes,CASE WHEN b.quota_bytes IS NULL THEN 0 ELSE
 COALESCE((SELECT sum(f.size) FROM file f WHERE f.bucket_id=b.entity_id),0) END::bigint AS used_bytes
FROM storage_bucket b WHERE b.entity_id=sqlc.arg(bucket);

-- name: DeletableFile :one
-- deleteFile's subject: the file verdict for the bound actor
-- (may read; may delete = the creator or FILE_DELETE on the bucket's owner), whether a chat message holds it as its media (it is
-- owner-managed: media retirement owns it), and whether a document or an attestation carries it.
-- The verdict is aggregated to one row, so the planner probes the carrier indexes once instead of hashing whole tables.
SELECT f.bucket_id,f.content_hash,f.attachment_state,
 COALESCE(a.can_read,false)::boolean AS can_read,COALESCE(a.can_read_upload_metadata,false)::boolean AS can_delete,
 EXISTS(SELECT 1 FROM message m WHERE m.media_file_id=f.id)::boolean AS owner_managed,
 (EXISTS(SELECT 1 FROM document d WHERE d.content_file_id=f.id)
  OR EXISTS(SELECT 1 FROM attestation t WHERE t.payload_file_id=f.id))::boolean AS carried
FROM file f CROSS JOIN LATERAL (SELECT bool_or(v.can_read) AS can_read,bool_or(v.can_read_upload_metadata) AS can_read_upload_metadata
 FROM file_access_set(bound_actor(),ARRAY[f.id]) AS v(id,can_read,can_read_upload_metadata,can_admin) WHERE v.id=f.id) a
WHERE f.id=sqlc.arg(id);

-- name: TrustedDeletableFile :one
-- The internal caller has authorized deletion. Read the file and its deletion constraints directly.
SELECT f.bucket_id,f.attachment_state,
 EXISTS(SELECT 1 FROM message m WHERE m.media_file_id=f.id)::boolean AS owner_managed,
 (EXISTS(SELECT 1 FROM document d WHERE d.content_file_id=f.id)
  OR EXISTS(SELECT 1 FROM attestation t WHERE t.payload_file_id=f.id))::boolean AS carried
FROM file f WHERE f.id=sqlc.arg(id);

-- name: DetachFileReferences :many
-- Clear the file's references and its WOPI tokens before the logical file row goes. Close-time retirements
-- and an unowned preview evict only tokens, so any other owner's live reference is preserved. A Matrix avatar locator is
-- never pointed elsewhere (trg_link_role): it goes with the avatar it names, and the statement returns its owners, whose
-- rooms the caller marks (MarkRoomChanges, #481).
WITH wopi_files AS MATERIALIZED (
 -- Keep the token delete on the requested key interval. ANY still selects the exact files inside it.
 SELECT array_agg(k.id ORDER BY k.id) AS ids FROM unnest(
  array_append(sqlc.arg(ids)::uuid[],sqlc.narg(unowned_preview)::uuid) || sqlc.arg(runtime_only_ids)::uuid[]) k(id)
 WHERE k.id IS NOT NULL
), slot_owners AS (
 -- The direct reference and its owner are written together.
 SELECT f.owner_entity_id FROM (SELECT DISTINCT unnest(sqlc.arg(ids)::uuid[]) AS id) requested
 CROSS JOIN LATERAL (SELECT owner_entity_id FROM file WHERE id=requested.id OFFSET 0) f
 WHERE f.owner_entity_id IS NOT NULL
), slots AS (
 UPDATE profile p SET avatar_file_id=CASE WHEN p.avatar_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.avatar_file_id END,
  avatar_alt=CASE WHEN p.avatar_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.avatar_alt END,
  banner_file_id=CASE WHEN p.banner_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.banner_file_id END,
  banner_alt=CASE WHEN p.banner_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.banner_alt END,
  banner_wide_file_id=CASE WHEN p.banner_wide_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.banner_wide_file_id END,
  banner_wide_alt=CASE WHEN p.banner_wide_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.banner_wide_alt END,
  card_file_id=CASE WHEN p.card_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.card_file_id END,
  card_alt=CASE WHEN p.card_file_id=ANY(sqlc.arg(ids)::uuid[]) THEN NULL ELSE p.card_alt END,
  updated_at=now()
 WHERE p.entity_id=ANY(ARRAY(SELECT s.owner_entity_id FROM slot_owners s))
  AND (p.avatar_file_id=ANY(sqlc.arg(ids)::uuid[]) OR p.banner_file_id=ANY(sqlc.arg(ids)::uuid[])
   OR p.banner_wide_file_id=ANY(sqlc.arg(ids)::uuid[]) OR p.card_file_id=ANY(sqlc.arg(ids)::uuid[])) RETURNING 1
),
gallery AS (DELETE FROM gallery_item g WHERE g.file_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1),
previews AS (UPDATE document d SET preview_file_id=NULL,updated_at=now() WHERE d.preview_file_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1),
avatars AS (DELETE FROM link l WHERE l.file_id=ANY(sqlc.arg(ids)::uuid[]) AND l.role=public.link_protocol_role('mxc_avatar')
 RETURNING l.owner_entity_id),
links AS (UPDATE link l SET file_id=NULL WHERE l.file_id=ANY(sqlc.arg(ids)::uuid[]) AND l.role<>public.link_protocol_role('mxc_avatar')
 RETURNING 1),
tokens AS (DELETE FROM access_tokens t USING wopi_files w
 WHERE t.file_id BETWEEN w.ids[1] AND w.ids[cardinality(w.ids)] AND t.file_id=ANY(w.ids) RETURNING 1)
SELECT DISTINCT owner_entity_id::uuid AS owner FROM avatars;

-- name: DeleteFileRows :one
-- The file rows go after their references have been detached.
WITH deleted AS (DELETE FROM file WHERE id=ANY(sqlc.arg(ids)::uuid[]) RETURNING 1)
SELECT count(*)::bigint AS deleted FROM deleted;

-- name: MediaReferenceOccurrences :many
-- The kept legacy by-reference route: the room and file of the mxc locator whose media id is ref. Legacy
-- matched externalReference within a storage bucket; the import keeps the reference only on the room's mxc link.
SELECT l.owner_entity_id AS room,l.file_id::uuid AS file_id FROM link l
WHERE l.role=link_protocol_role('mxc') AND l.file_id IS NOT NULL AND split_part(l.uri,'/',4)=sqlc.arg(ref)::text
ORDER BY l.id LIMIT 2;

-- name: RenamableFile :one
-- The kept internal PATCH /internal/file/{id}: the file's bucket, upload name and image dimensions, read in the
-- rename's transaction (no lock).
SELECT bucket_id,name,attachment_state,COALESCE((content_metadata->>'imageWidth')::int,0)::int AS image_width,
 COALESCE((content_metadata->>'imageHeight')::int,0)::int AS image_height
FROM file WHERE id=sqlc.arg(id);

-- name: RenameFile :exec
UPDATE file SET name=sqlc.arg(name) WHERE id=sqlc.arg(id);

-- name: ReplaceableFile :one
-- A content replace's subject (the imported file service's store-and-link): the stored type, the current content and the
-- bucket's size limit of a file that is not deleted.
SELECT f.mime,f.content_hash,sb.max_file_size,f.content_metadata FROM file f JOIN storage_bucket sb ON sb.entity_id=f.bucket_id
WHERE f.id=sqlc.arg(id);

-- name: FileReplacementQuota :one
SELECT f.bucket_id,f.size,b.quota_bytes,
 CASE WHEN sqlc.arg(size)::bigint>f.size AND b.quota_bytes IS NOT NULL THEN
  COALESCE((SELECT sum(charged.size) FROM file charged WHERE charged.bucket_id=b.entity_id),0) ELSE 0 END::bigint AS used_bytes
FROM file f JOIN storage_bucket b ON b.entity_id=f.bucket_id
WHERE f.id=sqlc.arg(file)::uuid AND f.content_hash=sqlc.arg(previous)::bytea;

-- name: ReplaceFileContent :one
-- Replaces a file's content in place when it still holds the content the replace read (else no row: the imported
-- compare-and-set conflict). Office and WOPI saves also update the document version, timestamp and draft lifetime.
-- The raw file operation leaves those fields to its caller. The adapter passes Go-assembled
-- content metadata. Office replacement may change the format and file name. The previous blob stays.
WITH replaced AS (
 UPDATE file f SET content_hash=sqlc.arg(hash)::bytea,mime=sqlc.arg(mime)::text,size=sqlc.arg(size)::bigint,
  name=COALESCE(sqlc.narg(name)::text,f.name),content_metadata=sqlc.arg(metadata)::jsonb
 WHERE f.id=sqlc.arg(file)::uuid AND f.bucket_id=sqlc.arg(bucket)::uuid
  AND f.content_hash=sqlc.arg(previous)::bytea RETURNING f.id AS file_id
),
-- A draft its creator saves lives one documents/draft_ttl from the save.
-- A missing interval is reported only if the changed document needed it, so the caller can roll back that save.
bumped AS (UPDATE document d SET content_version=d.content_version+1,updated_at=now(),
  draft_expires_at=CASE WHEN d.draft_expires_at IS NOT NULL
    AND (SELECT e.created_by FROM entity e WHERE e.id=d.id)=sqlc.narg(saver)::uuid
   THEN COALESCE(now()+sqlc.narg(draft_ttl)::interval,d.draft_expires_at) ELSE d.draft_expires_at END
 WHERE NOT sqlc.arg(content_only)::boolean AND d.content_file_id IN (SELECT file_id FROM replaced)
  AND (sqlc.narg(unlocked_document)::uuid IS NULL OR (
   d.id=sqlc.narg(unlocked_document)::uuid AND (d.wopi_lock IS NOT NULL AND d.wopi_lock_expires_at>now()) IS NOT TRUE
  )) RETURNING d.id,d.draft_expires_at)
SELECT count(*)::bigint AS replaced,
 (sqlc.narg(draft_ttl)::interval IS NULL AND EXISTS(
  SELECT FROM bumped b JOIN entity e ON e.id=b.id
  WHERE b.draft_expires_at IS NOT NULL AND e.created_by=sqlc.narg(saver)::uuid
 ))::boolean AS missing_draft_ttl
FROM replaced
WHERE sqlc.narg(unlocked_document)::uuid IS NULL OR EXISTS(SELECT FROM bumped);

-- name: RenameContentDocument :one
-- The editor's rename: the display name of the one document whose content the file is, and the file's name, together.
WITH doc AS (SELECT d.id FROM document d WHERE d.content_file_id=sqlc.arg(file)::uuid LIMIT 2),
renamed AS (
 UPDATE profile p SET display_name=sqlc.arg(display_name)::text,updated_at=now()
 WHERE p.entity_id=(SELECT id FROM doc LIMIT 1) AND (SELECT count(*) FROM doc)=1 RETURNING p.entity_id
),
named AS (UPDATE file f SET name=sqlc.arg(file_name)::text WHERE f.id=sqlc.arg(file)::uuid AND EXISTS(SELECT 1 FROM renamed))
SELECT entity_id FROM renamed;

-- name: ContentDocumentsOf :many
-- The documents whose content the file is; the caller admits exactly one.
SELECT d.id FROM document d WHERE d.content_file_id=sqlc.arg(file)::uuid LIMIT 2;

-- name: ReadableFileSources :many
-- The user-facing writer checks source READ once, before copying.
SELECT verdict.id::uuid FROM public.file_read_set(bound_actor(),sqlc.arg(files)::uuid[]) AS verdict(id,can_read)
WHERE verdict.can_read;

-- name: OwnerFileSources :many
SELECT id FROM file WHERE owner_entity_id=sqlc.arg(owner)::uuid AND id=ANY(sqlc.arg(files)::uuid[]);

-- name: ReferenceAdmittedFiles :one
-- The caller has admitted these IDs: each becomes the owner's file and records attachment.
-- It returns the files refused for sitting outside the owner's bucket (AKF01; a text mention
-- outside it is skipped) or for having another owner; the caller fails on any.
WITH bucket AS MATERIALIZED (
 SELECT entity_bucket(sqlc.arg(owner)::uuid) AS id
), mentioned AS MATERIALIZED (
 SELECT f.id,f.bucket_id=b.id AS in_bucket
 FROM (SELECT DISTINCT unnest(sqlc.arg(files)::uuid[]) AS id) requested
 CROSS JOIN LATERAL (SELECT id,bucket_id FROM file WHERE id=requested.id OFFSET 0) f CROSS JOIN bucket b
), owned AS (
 UPDATE file f SET owner_entity_id=sqlc.arg(owner)::uuid,attachment_state='attached'
 WHERE f.id=ANY(ARRAY(SELECT m.id FROM mentioned m WHERE m.in_bucket))
  AND (f.owner_entity_id IS NULL OR f.owner_entity_id=sqlc.arg(owner)::uuid) RETURNING f.id
)
SELECT count(*)::bigint AS refused FROM mentioned m
WHERE (m.in_bucket OR NOT sqlc.arg(same_bucket_only)::boolean) AND NOT EXISTS(SELECT FROM owned o WHERE o.id=m.id);

-- name: AttachableFile :one
-- attachFile's and detachFile's subject, read in their transaction: READ and the role's privilege on the owner, the bound
-- actor's one file READ verdict, whether the live file sits in the owner's bucket (AKF01),
-- its type and measured image, the platform's slot constraints (visual_constraints) and the owner's present uses of the file.
WITH decisions AS MATERIALIZED (
 SELECT d.target,d.privilege,d.allowed FROM public.authz_evaluate(ARRAY[
  ROW(sqlc.arg(owner)::uuid,'READ'::public.authz_privilege)::public.authz_demand,
  ROW(sqlc.arg(owner)::uuid,sqlc.arg(privilege)::public.authz_privilege)::public.authz_demand
 ],false) AS d(target,privilege,allowed,proofs)
), readable AS MATERIALIZED (
 SELECT r.can_read FROM public.file_read_set(bound_actor(),ARRAY[sqlc.arg(file)::uuid]) AS r(id,can_read)
), slots AS (
 SELECT CASE sqlc.arg(slot)::text WHEN 'avatar' THEN p.avatar_file_id WHEN 'banner' THEN p.banner_file_id
  WHEN 'banner_wide' THEN p.banner_wide_file_id WHEN 'card' THEN p.card_file_id END AS file_id
 FROM profile p WHERE p.entity_id=sqlc.arg(owner)::uuid
)
SELECT (EXISTS(SELECT FROM entity e WHERE e.id=sqlc.arg(owner)::uuid)
  AND COALESCE((SELECT d.allowed FROM decisions d WHERE d.privilege='READ'),false))::boolean AS owner_readable,
 COALESCE((SELECT d.allowed FROM decisions d WHERE d.privilege=sqlc.arg(privilege)::public.authz_privilege),false)::boolean AS owner_allowed,
 (f.id IS NOT NULL)::boolean AS live,
 COALESCE((SELECT r.can_read FROM readable r),false)::boolean AS can_read,
 COALESCE(f.bucket_id=entity_bucket(sqlc.arg(owner)::uuid),false)::boolean AS in_owner_bucket,
 COALESCE(f.mime,'')::text AS mime,
 COALESCE((f.content_metadata->>'imageWidth')::int,0)::int AS image_width,
 COALESCE((f.content_metadata->>'imageHeight')::int,0)::int AS image_height,
 COALESCE((SELECT c.options->'visual_constraints' FROM entity_type_config c WHERE c.entity_type='platform'),'[]'::jsonb)::jsonb AS constraints,
 EXISTS(SELECT FROM slots)::boolean AS has_profile,
 (SELECT s.file_id FROM slots s)::uuid AS slot_file,
 EXISTS(SELECT FROM gallery_item g WHERE g.owner_entity_id=sqlc.arg(owner)::uuid AND g.file_id=sqlc.arg(file)::uuid)::boolean AS in_gallery,
 COALESCE(f.owner_entity_id=sqlc.arg(owner)::uuid,false)::boolean AS owner_row
FROM (SELECT 1) one LEFT JOIN file f ON f.id=sqlc.arg(file)::uuid;

-- name: OwnerNamedFileUses :many
-- The owner's use without a named carrier is the text/asset use. Find the requested owner's files already used by named carriers.
WITH named AS MATERIALIZED (
 SELECT slot.id FROM profile p,
  unnest(ARRAY[p.avatar_file_id,p.banner_file_id,p.banner_wide_file_id,p.card_file_id]) slot(id)
 WHERE p.entity_id=sqlc.arg(owner)::uuid
 UNION ALL SELECT g.file_id FROM gallery_item g WHERE g.owner_entity_id=sqlc.arg(owner)::uuid AND g.file_id=ANY(sqlc.arg(files)::uuid[])
 UNION ALL SELECT slot.id FROM document d,unnest(ARRAY[d.preview_file_id,d.content_file_id]) slot(id)
 WHERE d.id=sqlc.arg(owner)::uuid
 UNION ALL SELECT l.file_id FROM link l WHERE l.owner_entity_id=sqlc.arg(owner)::uuid AND l.file_id=ANY(sqlc.arg(files)::uuid[])
 UNION ALL SELECT m.media_file_id FROM message m WHERE m.scope_id=sqlc.arg(owner)::uuid AND m.media_file_id=ANY(sqlc.arg(files)::uuid[])
 UNION ALL SELECT a.payload_file_id FROM attestation a WHERE a.subject_entity_id=sqlc.arg(owner)::uuid AND a.payload_file_id=ANY(sqlc.arg(files)::uuid[])
)
SELECT f.id AS file_id FROM file f
WHERE f.owner_entity_id=sqlc.arg(owner)::uuid AND f.id=ANY(sqlc.arg(files)::uuid[])
 AND f.id=ANY(ARRAY(SELECT n.id FROM named n));

-- name: AvatarRepairTarget :one
SELECT p.avatar_file_id,b.entity_id AS bucket,COALESCE(i.external_id::uuid,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS identity,
 LEAST(b.max_file_size,(platform.options#>>'{upload_flows,avatar,max_file_size}')::bigint)::bigint AS max_size
FROM profile p JOIN entity e ON e.id=p.entity_id
JOIN entity_type_config t ON t.entity_type=e.entity_type AND t.is_actor
JOIN entity_type_config platform ON platform.entity_type='platform'
JOIN storage_bucket b ON b.entity_id=entity_bucket(e.id)
LEFT JOIN identity_binding i ON p.avatar_file_id IS NULL AND i.actor_id=e.id AND i.provider='kratos' AND i.state='bound'
WHERE p.entity_id=sqlc.arg(id)::uuid;

-- name: AvatarRepairAttachment :one
SELECT f.mime,COALESCE((f.content_metadata->>'imageWidth')::int,0)::int AS width,
 COALESCE((f.content_metadata->>'imageHeight')::int,0)::int AS height,
 (platform.options->'visual_constraints')::jsonb AS constraints
FROM file f CROSS JOIN entity_type_config platform
WHERE f.id=sqlc.arg(id)::uuid AND f.attachment_state='never' AND platform.entity_type='platform';

-- name: SetProfileSlotFile :one
-- Return the file displaced by the write. OLD is the row the UPDATE actually changed, including after a concurrent update.
-- Return avatar locator eligibility from the touched owner’s declared type.
WITH slot AS (
 UPDATE profile p SET
  avatar_file_id=CASE WHEN sqlc.arg(slot)::text='avatar' THEN sqlc.narg(file)::uuid ELSE p.avatar_file_id END,
  avatar_alt=CASE WHEN sqlc.arg(slot)::text='avatar' THEN sqlc.narg(alt)::text ELSE p.avatar_alt END,
  banner_file_id=CASE WHEN sqlc.arg(slot)::text='banner' THEN sqlc.narg(file)::uuid ELSE p.banner_file_id END,
  banner_alt=CASE WHEN sqlc.arg(slot)::text='banner' THEN sqlc.narg(alt)::text ELSE p.banner_alt END,
  banner_wide_file_id=CASE WHEN sqlc.arg(slot)::text='banner_wide' THEN sqlc.narg(file)::uuid ELSE p.banner_wide_file_id END,
  banner_wide_alt=CASE WHEN sqlc.arg(slot)::text='banner_wide' THEN sqlc.narg(alt)::text ELSE p.banner_wide_alt END,
  card_file_id=CASE WHEN sqlc.arg(slot)::text='card' THEN sqlc.narg(file)::uuid ELSE p.card_file_id END,
  card_alt=CASE WHEN sqlc.arg(slot)::text='card' THEN sqlc.narg(alt)::text ELSE p.card_alt END,
  updated_at=now()
 WHERE p.entity_id=sqlc.arg(owner)::uuid
  AND (NOT sqlc.arg(only_empty_avatar)::boolean OR p.avatar_file_id IS NULL)
  AND (sqlc.narg(expected_file)::uuid IS NULL OR sqlc.narg(expected_file)::uuid =
   CASE sqlc.arg(slot)::text WHEN 'avatar' THEN p.avatar_file_id WHEN 'banner' THEN p.banner_file_id
    WHEN 'banner_wide' THEN p.banner_wide_file_id WHEN 'card' THEN p.card_file_id END)
 RETURNING p.entity_id, CASE sqlc.arg(slot)::text WHEN 'avatar' THEN old.avatar_file_id WHEN 'banner' THEN old.banner_file_id
  WHEN 'banner_wide' THEN old.banner_wide_file_id WHEN 'card' THEN old.card_file_id END AS displaced
), touched AS (
 UPDATE entity e SET updated_at=now() FROM slot WHERE e.id=slot.entity_id
 RETURNING e.entity_type,slot.displaced
)
SELECT COALESCE(t.displaced,'00000000-0000-0000-0000-000000000000')::uuid AS displaced,
 (sqlc.arg(slot)::text='avatar' AND EXISTS (
  SELECT FROM entity_type_config c WHERE c.entity_type=t.entity_type AND NOT public.face_is_fixed(c.options)
   AND (c.is_actor OR t.entity_type='room' OR c.options#>'{messaging,matrix_space}'='true'::jsonb)
 ))::boolean AS matrix_avatar
FROM touched t;

-- name: SetImageAspectRatio :exec
-- A profile image's display aspect ratio is its file's imageAspectRatio, as imported files carry legacy visual.aspectRatio, and
-- every reader of the slots reads it (file references contract (a)).
UPDATE file SET content_metadata=content_metadata||jsonb_build_object('imageAspectRatio',sqlc.arg(aspect_ratio)::float8)
WHERE id=sqlc.arg(file)::uuid;

-- name: SetGalleryItem :many
-- A gallery image (file references contract (c)): attaching it again changes its order, alt and ratio in place and keeps its
-- name, so an editor reorders without knowing it; a new item without an order goes last, the
-- first at 1, as legacy addVisualToMediaGallery (media.gallery.service.ts:86-95); the owner's change is its own updated_at.
-- Start at 1 only when there are no existing items and the first new item has no explicit order.
WITH items AS MATERIALIZED (
 SELECT (i.value->>'file_id')::uuid AS file_id,(i.value->>'sort_order')::int AS sort_order,
  i.value->>'alt' AS alt,i.value->>'display_name' AS display_name,
  (i.value->>'aspect_ratio')::float8 AS aspect_ratio,i.ordinality
 FROM jsonb_array_elements(sqlc.arg(items)::jsonb) WITH ORDINALITY AS i(value,ordinality)
), changed AS (
 UPDATE gallery_item g SET sort_order=COALESCE(i.sort_order,g.sort_order),alt=i.alt,aspect_ratio=i.aspect_ratio
 FROM items i WHERE g.owner_entity_id=sqlc.arg(owner)::uuid AND g.file_id=i.file_id RETURNING g.file_id
), pending AS (
 SELECT i.*, count(*) FILTER (WHERE i.sort_order IS NULL) OVER (ORDER BY i.ordinality)::int AS appended
 FROM items i WHERE NOT EXISTS(SELECT FROM changed c WHERE c.file_id=i.file_id)
), added AS (
 INSERT INTO gallery_item(owner_entity_id,file_id,sort_order,alt,display_name,aspect_ratio,created_by)
 SELECT sqlc.arg(owner)::uuid,i.file_id,
  COALESCE(i.sort_order,GREATEST(
   COALESCE((SELECT max(g.sort_order) FROM gallery_item g WHERE g.owner_entity_id=sqlc.arg(owner)::uuid),
    first_value(CASE WHEN i.sort_order IS NULL THEN 0 END) OVER (ORDER BY i.ordinality)),
   max(i.sort_order::bigint-i.appended) OVER (ORDER BY i.ordinality))+i.appended),
  i.alt,i.display_name,i.aspect_ratio,sqlc.arg(author)::uuid
 FROM pending i ORDER BY i.ordinality RETURNING file_id
), touched AS (
 UPDATE entity e SET updated_at=now() WHERE e.id=sqlc.arg(owner)::uuid
)
SELECT file_id FROM added;

-- name: RemoveGalleryItem :exec
WITH gone AS (DELETE FROM gallery_item g WHERE g.owner_entity_id=sqlc.arg(owner)::uuid AND g.file_id=sqlc.arg(file)::uuid RETURNING g.owner_entity_id)
UPDATE entity e SET updated_at=now() WHERE e.id IN (SELECT owner_entity_id FROM gone);

-- name: ReleaseOwnerFile :exec
-- The shared Go release checks saved text first. After the owner's last direct carrier the file row goes with its WOPI tokens
-- and its blob stays.
WITH released AS (
 DELETE FROM file f WHERE f.owner_entity_id=sqlc.arg(owner)::uuid AND f.id=ANY(sqlc.arg(files)::uuid[])
  AND NOT EXISTS(SELECT FROM profile p WHERE p.entity_id=f.owner_entity_id
   AND f.id IN (p.avatar_file_id,p.banner_file_id,p.banner_wide_file_id,p.card_file_id))
  AND NOT EXISTS(SELECT FROM gallery_item g WHERE g.owner_entity_id=f.owner_entity_id AND g.file_id=f.id)
  AND NOT EXISTS(SELECT FROM document d WHERE d.id=f.owner_entity_id AND f.id IN (d.preview_file_id,d.content_file_id))
  AND NOT EXISTS(SELECT FROM link l WHERE l.owner_entity_id=f.owner_entity_id AND l.file_id=f.id)
  AND NOT EXISTS(SELECT FROM message m WHERE m.scope_id=f.owner_entity_id AND m.media_file_id=f.id)
  AND NOT EXISTS(SELECT FROM attestation a WHERE a.subject_entity_id=f.owner_entity_id AND a.payload_file_id=f.id)
 RETURNING f.id
), tokens AS MATERIALIZED (
 -- Keep the token delete on the released key interval, as DetachFileReferences does.
 SELECT array_agg(id ORDER BY id) AS ids FROM released
)
DELETE FROM access_tokens t USING tokens k
WHERE t.file_id BETWEEN k.ids[1] AND k.ids[cardinality(k.ids)] AND t.file_id=ANY(k.ids);

-- name: StorageScope :one
-- The Storage tab's gate and scope: the resource exists and the bound actor may READ it (legacy space.storageAggregator
-- under READ, space.resolver.fields.ts:173-175); then the buckets an entity of its scope owns (its subtree, a subspace's
-- only when asked) and, only when the listed total is selected, how many of their files the bound actor may list (the one
-- file verdict over every user-facing file: a count reads them all, the page never does).
WITH RECURSIVE gate AS MATERIALIZED (
 SELECT COALESCE((SELECT d.allowed FROM public.authz_evaluate(ARRAY[ROW(e.id,'READ'::public.authz_privilege)::public.authz_demand],false)
  AS d(target,privilege,allowed,proofs)),false) AS readable
 FROM entity e WHERE e.id=sqlc.arg(resource)::uuid
), scope AS (
 SELECT e.id FROM gate g JOIN entity e ON g.readable AND e.id=sqlc.arg(resource)::uuid
 UNION ALL
 SELECT c.id FROM scope s CROSS JOIN LATERAL (SELECT id,entity_type FROM entity WHERE parent_id=s.id AND id<>parent_id OFFSET 0) c
 WHERE sqlc.arg(include_subspaces)::boolean OR c.entity_type<>'space'
), buckets AS MATERIALIZED (
 SELECT b.entity_id AS id FROM storage_bucket b WHERE b.entity_id=ANY(ARRAY(SELECT s.id FROM scope s))
), stored AS MATERIALIZED (
 SELECT f.id FROM file f WHERE sqlc.arg(total)::boolean AND f.bucket_id=ANY(ARRAY(SELECT b.id FROM buckets b))
), carried AS MATERIALIZED (
 -- a file a document carries as its content or an attestation as its payload is not user-facing
 SELECT d.content_file_id AS id FROM document d WHERE d.content_file_id=ANY(ARRAY(SELECT x.id FROM stored x))
 UNION ALL SELECT t.payload_file_id FROM attestation t WHERE t.payload_file_id=ANY(ARRAY(SELECT x.id FROM stored x))
)
SELECT g.readable::boolean AS readable,ARRAY(SELECT b.id FROM buckets b)::uuid[] AS buckets,
 CASE WHEN sqlc.arg(total)::boolean THEN (SELECT count(*) FROM public.file_access_set(bound_actor(),
  ARRAY(SELECT id FROM stored EXCEPT SELECT id FROM carried)) AS a(id,can_read,can_read_upload_metadata,can_admin)
  WHERE a.can_read OR a.can_admin) ELSE 0 END::bigint AS total
FROM gate g;

-- name: StorageFilesRound :many
-- One round of a Storage tab page (#237): the first span files after the cursor in upload order over the scope's buckets,
-- each bucket read from the cursor in idx_file_bucket (index only) and stopped at the span, those files' rows by their
-- keys, and whether the bound actor may list each (the one file verdict for these files only: a user-facing file it may
-- read or whose bucket it administers). A file a document carries as its content or an attestation as its payload is not
-- user-facing (legacy isUserFacingDocument, storage.bucket.service.ts:749-757; deleteFile answers it absent).
WITH source AS (
 SELECT k.id,k.created_at FROM unnest(sqlc.arg(buckets)::uuid[]) b(id) CROSS JOIN LATERAL (
  SELECT f.id,f.created_at FROM file f WHERE f.bucket_id=b.id
   AND (f.created_at,f.id)>(COALESCE(sqlc.narg(after_at)::timestamptz,'-infinity'),COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000'))
  ORDER BY f.created_at,f.id LIMIT sqlc.arg(span)::integer) k
 ORDER BY k.created_at,k.id LIMIT sqlc.arg(span)::integer
), verdict AS (
 SELECT a.id,a.can_read_upload_metadata,a.can_admin FROM public.file_access_set(bound_actor(),ARRAY(
  SELECT s.id FROM source s WHERE NOT EXISTS(SELECT FROM document d WHERE d.content_file_id=s.id)
   AND NOT EXISTS(SELECT FROM attestation t WHERE t.payload_file_id=s.id))) AS a(id,can_read,can_read_upload_metadata,can_admin)
 WHERE a.can_read OR a.can_admin
), managed AS (
 SELECT DISTINCT m.media_file_id AS id FROM message m WHERE m.media_file_id=ANY(ARRAY(SELECT v.id FROM verdict v))
)
SELECT s.id,s.created_at,(v.id IS NOT NULL)::boolean AS listed,f.bucket_id,f.mime,f.size,f.name,f.created_by,
 COALESCE(v.can_read_upload_metadata,false)::boolean AS can_name,COALESCE(v.can_admin,false)::boolean AS can_admin,
 (m.id IS NOT NULL)::boolean AS owner_managed
FROM source s CROSS JOIN LATERAL (SELECT f.bucket_id,f.mime,f.size,f.name,f.created_by FROM file f WHERE f.id=s.id OFFSET 0) f
LEFT JOIN verdict v ON v.id=s.id LEFT JOIN managed m ON m.id=s.id
ORDER BY s.created_at,s.id;

-- name: CopyFiles :many
-- The one file-copy writer. An existing text or asset use keeps its ID.
-- A distinct carrier may claim an unused same-bucket upload; otherwise it gets a fresh row.
-- An explicit bucket selects the trusted HTTP copy, which always writes a fresh row.
-- A pinned position copies the blob its caller observed (a capture's pinned artifact).
WITH requested AS MATERIALIZED (
 SELECT sqlc.narg(direct_bucket)::uuid IS NOT NULL AS direct,
  CASE WHEN sqlc.narg(direct_bucket)::uuid IS NOT NULL THEN sqlc.narg(direct_bucket)::uuid ELSE entity_bucket(sqlc.narg(owner)::uuid) END AS bucket
), target AS (
 SELECT r.direct,b.entity_id AS bucket,b.quota_bytes,
  CASE WHEN b.quota_bytes IS NULL THEN 0 ELSE
   COALESCE((SELECT sum(f.size) FROM file f WHERE f.bucket_id=b.entity_id),0) END::bigint AS used_bytes
 FROM requested r JOIN storage_bucket b ON b.entity_id=r.bucket
), source AS MATERIALIZED (
 SELECT f.id,f.bucket_id,f.content_hash,f.mime,f.size,f.name,f.content_metadata,f.created_by,f.owner_entity_id
 FROM file f WHERE f.id=ANY(sqlc.arg(sources)::uuid[])
), first_use AS (
 UPDATE file f SET attachment_state='attached' FROM source s CROSS JOIN target t
 WHERE sqlc.arg(for_use)::boolean AND NOT t.direct AND s.bucket_id=t.bucket
  AND f.id=s.id AND f.bucket_id=t.bucket AND f.attachment_state='never'
 RETURNING f.id
), occurrences AS (
 SELECT r.id,r.position,NULLIF((sqlc.arg(reserved)::uuid[])[r.position::int],'00000000-0000-0000-0000-000000000000'::uuid) AS reserved,
  (r.position=min(r.position) OVER (PARTITION BY r.id)) AS first
 FROM unnest(sqlc.arg(sources)::uuid[]) WITH ORDINALITY AS r(id,position)
), chosen AS MATERIALIZED (
 SELECT s.*,o.position,o.reserved,
  (t.direct OR s.bucket_id<>t.bucket OR (sqlc.arg(for_use)::boolean AND (a.id IS NULL OR NOT o.first))
   OR (NOT sqlc.arg(for_use)::boolean AND (COALESCE(s.id=ANY(sqlc.arg(named_only)::uuid[]),false)
    OR s.owner_entity_id IS DISTINCT FROM sqlc.narg(owner)::uuid))) AS copied
 FROM source s JOIN occurrences o ON o.id=s.id CROSS JOIN target t LEFT JOIN first_use a ON a.id=s.id
 WHERE sqlc.arg(for_use)::boolean OR sqlc.arg(for_links)::boolean OR o.first
), copies AS MATERIALIZED (
 SELECT c.*,CASE WHEN c.copied THEN COALESCE(c.reserved,uuidv7()) ELSE c.id END AS copy FROM chosen c
), inserted AS (
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT s.copy,t.bucket,COALESCE((sqlc.narg(pinned_hashes)::bytea[])[s.position::int],s.content_hash),s.mime,
  COALESCE((sqlc.narg(pinned_sizes)::bigint[])[s.position::int],s.size),COALESCE(sqlc.narg(override_name)::text,s.name),s.content_metadata,
  CASE WHEN t.direct THEN sqlc.narg(creator)::uuid ELSE COALESCE(sqlc.narg(creator)::uuid,s.created_by) END,'attached'
 FROM copies s CROSS JOIN target t WHERE s.copied
)
SELECT s.id AS source,s.position::bigint AS position,s.copy::uuid AS copy,s.copied::boolean AS copied,
 COALESCE((sqlc.narg(pinned_sizes)::bigint[])[s.position::int],s.size)::bigint AS size,t.quota_bytes,t.used_bytes,s.mime
FROM copies s CROSS JOIN target t ORDER BY s.position;

-- name: OwnerTexts :many
-- The texts an owner holds that the inline derivation reads (referenceCreatedFiles): its profile description, its template,
-- space or post settings and its attribute values, each with its place. Release also checks the other saved text carriers.
WITH owned_sets AS MATERIALIZED (
 SELECT s.id,s.settings FROM choice_set s
 WHERE sqlc.arg(include_reference_texts)::boolean AND s.owner_entity_id=sqlc.arg(owner)::uuid
)
SELECT 'profile'::text AS place,'00000000-0000-0000-0000-000000000000'::uuid AS attribute,p.description::text AS body
FROM profile p WHERE p.entity_id=sqlc.arg(owner)::uuid AND p.description IS NOT NULL
UNION ALL SELECT 'template','00000000-0000-0000-0000-000000000000'::uuid,t.settings::text FROM template t WHERE t.id=sqlc.arg(owner)::uuid
UNION ALL SELECT 'space','00000000-0000-0000-0000-000000000000'::uuid,s.settings::text FROM space s WHERE s.id=sqlc.arg(owner)::uuid
UNION ALL SELECT text.place,'00000000-0000-0000-0000-000000000000'::uuid,text.body FROM post p
CROSS JOIN LATERAL (VALUES ('post',p.settings::text),
 ('response_defaults',p.response_defaults::text)) text(place,body)
WHERE p.id=sqlc.arg(owner)::uuid AND text.body IS NOT NULL
UNION ALL SELECT 'document','00000000-0000-0000-0000-000000000000'::uuid,d.settings::text FROM document d WHERE d.id=sqlc.arg(owner)::uuid
UNION ALL SELECT 'attribute',a.attribute_type_id,a.value::text FROM entity_attribute a WHERE a.entity_id=sqlc.arg(owner)::uuid
UNION ALL SELECT 'reference','00000000-0000-0000-0000-000000000000'::uuid,extra.body FROM (
 SELECT s.settings::text AS body FROM owned_sets s
 UNION ALL SELECT concat_ws(' ',c.value,c.description,c.settings::text)::text FROM choice c
 WHERE (SELECT EXISTS(SELECT 1 FROM owned_sets)) AND c.choice_set_id=ANY(ARRAY(SELECT s.id FROM owned_sets s))
 UNION ALL SELECT text.body FROM link l
 CROSS JOIN LATERAL unnest(ARRAY[l.uri,l.title,l.description]) AS text(body)
 WHERE l.owner_entity_id=sqlc.arg(owner)::uuid AND text.body IS NOT NULL
 UNION ALL SELECT jsonb_build_object('message',r.message,'answers',r.answers)::text FROM membership_request r
 WHERE r.id=sqlc.arg(owner)::uuid AND (r.message IS NOT NULL OR r.answers IS NOT NULL)
 UNION ALL SELECT jsonb_build_object('body',m.payload->>'body','formatted_body',m.payload->>'formatted_body')::text FROM message m
 WHERE m.scope_id=sqlc.arg(owner)::uuid AND (m.payload->>'body' IS NOT NULL OR m.payload->>'formatted_body' IS NOT NULL)
) extra WHERE sqlc.arg(include_reference_texts)::boolean;

-- name: RewriteOwnerTexts :exec
-- Writes an owner's rewritten texts back to their places (referenceCreatedFiles; OwnerTexts).
WITH text AS (
 SELECT p.place,a.attribute,b.body FROM unnest(sqlc.arg(places)::text[]) WITH ORDINALITY AS p(place,n)
 JOIN unnest(sqlc.arg(attributes)::uuid[]) WITH ORDINALITY AS a(attribute,n) USING(n) JOIN unnest(sqlc.arg(bodies)::text[]) WITH ORDINALITY AS b(body,n) USING(n)
), profiles AS (
 UPDATE profile x SET description=t.body,updated_at=now() FROM text t WHERE t.place='profile' AND x.entity_id=sqlc.arg(owner)::uuid
), templates AS (
 UPDATE template x SET settings=t.body::jsonb,updated_at=now() FROM text t WHERE t.place='template' AND x.id=sqlc.arg(owner)::uuid
), spaces AS (
 UPDATE space x SET settings=t.body::jsonb,updated_at=now() FROM text t WHERE t.place='space' AND x.id=sqlc.arg(owner)::uuid
), posts AS (
 UPDATE post x SET
 settings=COALESCE((SELECT t.body::jsonb FROM text t WHERE t.place='post'),x.settings),
 response_defaults=COALESCE((SELECT t.body::jsonb FROM text t WHERE t.place='response_defaults'),x.response_defaults),
 updated_at=now()
 WHERE x.id=sqlc.arg(owner)::uuid AND EXISTS (SELECT FROM text t WHERE t.place IN ('post','response_defaults'))
), documents AS (
 UPDATE document d SET settings=t.body::jsonb,updated_at=now() FROM text t WHERE t.place='document' AND d.id=sqlc.arg(owner)::uuid
)
UPDATE entity_attribute x SET value=t.body::jsonb,updated_at=now() FROM text t
WHERE t.place='attribute' AND x.entity_id=sqlc.arg(owner)::uuid AND x.attribute_type_id=t.attribute;

-- name: SaveMembershipRequestText :exec
UPDATE membership_request SET message=sqlc.narg(message)::text,answers=sqlc.narg(answers)::jsonb
WHERE id=sqlc.arg(request)::uuid;

-- name: LegacyFileByID :one
SELECT * FROM file WHERE id=sqlc.arg(id)::uuid;

-- name: LegacyBlobByHash :one
SELECT name,size FROM blob WHERE content_hash=sqlc.arg(hash)::bytea AND committed;

-- name: InsertLegacyFile :one
INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
VALUES(COALESCE(sqlc.narg(id)::uuid,uuidv7()),sqlc.arg(bucket)::uuid,sqlc.arg(hash)::bytea,sqlc.arg(mime)::text,sqlc.arg(size)::bigint,sqlc.arg(name)::text,
 sqlc.arg(metadata)::jsonb,sqlc.narg(creator)::uuid,sqlc.arg(state)::text)
RETURNING *;

-- name: PatchLegacyFile :one
UPDATE file f SET bucket_id=COALESCE(sqlc.narg(bucket)::uuid,f.bucket_id),
 name=COALESCE(sqlc.narg(name)::text,f.name),attachment_state=COALESCE(sqlc.narg(state)::text,f.attachment_state),
 created_by=CASE WHEN sqlc.arg(set_creator)::boolean THEN sqlc.narg(creator)::uuid ELSE f.created_by END
WHERE f.id=sqlc.arg(id)::uuid AND (sqlc.narg(expected)::uuid IS NULL OR f.bucket_id=sqlc.narg(expected)::uuid)
 AND (sqlc.narg(state)::text IS DISTINCT FROM 'never' OR f.attachment_state='never')
 AND (sqlc.narg(bucket)::uuid IS NULL OR f.bucket_id=sqlc.narg(bucket)::uuid OR (
  (f.owner_entity_id IS NULL OR entity_bucket(f.owner_entity_id)=sqlc.narg(bucket)::uuid)
  AND NOT EXISTS (SELECT FROM link l WHERE l.file_id=f.id AND entity_bucket(l.owner_entity_id) IS DISTINCT FROM sqlc.narg(bucket)::uuid)))
RETURNING f.*;

-- name: BackfillFileDimensions :execrows
UPDATE file SET content_metadata=content_metadata||sqlc.arg(dimensions)::jsonb
WHERE id=sqlc.arg(id)::uuid AND content_hash=sqlc.arg(hash)::bytea
 AND NOT (content_metadata ?| ARRAY['imageWidth','imageHeight','_decodeFailed']);

-- name: ReleaseUnkeptDocumentFileRefs :many
-- Release only the closing document's unkept files and return them, now unowned.
UPDATE file f SET owner_entity_id=NULL FROM document d
WHERE f.owner_entity_id=d.id AND d.id=sqlc.arg(item)::uuid
 AND f.id IS DISTINCT FROM d.content_file_id AND f.id IS DISTINCT FROM d.preview_file_id
 AND NOT COALESCE(f.id=ANY(sqlc.arg(keep)::uuid[]),false)
RETURNING f.id AS file_id;

-- name: OfficePreviewTarget :one
-- One Office document owns the source. Only an automatic preview is eligible for background rendering.
SELECT d.id,d.content_file_id::uuid AS source_id,f.bucket_id,d.preview_file_id,d.content_version,
 f.content_hash AS source_hash,COALESCE(p.content_hash,''::bytea) AS preview_hash,f.mime
FROM document d JOIN file f ON f.id=d.content_file_id
LEFT JOIN file p ON p.id=d.preview_file_id
WHERE (d.id=sqlc.arg(document)::uuid OR d.content_file_id=sqlc.arg(file)::uuid)
 AND public.document_engine(d.doc_type)='wopi'
 AND COALESCE((SELECT a.value->>'mode' FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=d.id AND t.namespace='core' AND t.name='preview_settings'),'auto')='auto';

-- name: MissingOfficePreviews :many
SELECT d.id FROM document d JOIN file f ON f.id=d.content_file_id
JOIN blob b ON b.content_hash=f.content_hash AND b.committed
WHERE public.document_engine(d.doc_type)='wopi' AND d.preview_file_id IS NULL
ORDER BY d.id;

-- name: SetOfficePreview :execrows
-- The rendered source is still the content, the preview is still automatic and nothing replaced it meanwhile. Other writes
-- to the document, such as a post adopting it, leave the render valid. The version is the document row's own check: a save
-- committed while this write waits bumps it, and the hash covers the repairs that change the bytes without it.
UPDATE document d SET preview_file_id=sqlc.arg(new_preview)::uuid,updated_at=now()
WHERE d.id=sqlc.arg(document)::uuid AND d.content_file_id=sqlc.arg(source_id)::uuid
 AND d.content_version=sqlc.arg(content_version)::bigint
 AND d.preview_file_id IS NOT DISTINCT FROM sqlc.narg(old_preview)::uuid
 AND EXISTS (SELECT FROM file f WHERE f.id=d.content_file_id AND f.content_hash=sqlc.arg(source_hash)::bytea)
 AND COALESCE((SELECT a.value->>'mode' FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=d.id AND t.namespace='core' AND t.name='preview_settings'),'auto')='auto';

-- name: FileRepairSnapshots :many
SELECT d.id AS owner,d.doc_type::text AS kind,d.content_version,f.id AS file,f.bucket_id AS bucket,
 f.content_hash AS hash,f.size,f.name,f.mime
FROM document d JOIN file f ON f.id=d.content_file_id
WHERE d.id>sqlc.arg(after)::uuid AND public.document_engine(d.doc_type)='yjs'
ORDER BY d.id LIMIT 100;
