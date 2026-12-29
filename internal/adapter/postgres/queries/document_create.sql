-- name: DocumentCreationState :one
-- createDocument's subject: the parent's READ and the role's creation privilege, the document type's engine and introduction
-- entitlement, and the parent's bucket, where a blank office document's zero bytes are ingested.
WITH required AS MATERIALIZED (
 SELECT public.document_creation_privilege(sqlc.arg(role)::public.authz_creation_context) AS operation
), decisions AS MATERIALIZED (
 SELECT result.* FROM required CROSS JOIN LATERAL public.authz_evaluate(ARRAY[
  ROW(sqlc.arg(parent)::uuid,'READ'::public.authz_privilege)::public.authz_demand,
  ROW(sqlc.arg(parent)::uuid,required.operation)::public.authz_demand
 ],false) AS result(target,privilege,allowed,proofs)
)
SELECT e.entity_type, public.document_engine(sqlc.arg(doc_type)::public.authz_entity_kind)::text AS engine,
 required.operation,e.id AS resource,COALESCE(entity_bucket(e.id),'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS bucket,
 COALESCE((SELECT allowed FROM decisions WHERE target=e.id AND privilege='READ'),false)::boolean AS readable,
 COALESCE((SELECT allowed FROM decisions WHERE target=e.id AND privilege=required.operation),false)::boolean AS writable,
 (cfg.options#>>ARRAY['introduction_entitlement_by_engine',public.document_engine(sqlc.arg(doc_type)::public.authz_entity_kind)] IS NULL
  OR EXISTS(SELECT 1 FROM space_entitlements(entity_space(e.id)) entitlement
    WHERE entitlement.entitlement=cfg.options#>>ARRAY['introduction_entitlement_by_engine',public.document_engine(sqlc.arg(doc_type)::public.authz_entity_kind)]))::boolean AS entitled,
 containing.id AS post_space,COALESCE((frame.value).string_value,p.content_kind::text,'')::text AS post_content_kind,
 p.allowed_response_types AS post_response_types,p.response_policy AS post_response_policy,
 host.id AS response_parent,host.allowed_response_types AS response_parent_types,host.response_policy AS response_parent_policy,
 COALESCE((host_frame.value).string_value,host.content_kind::text,'')::text AS response_parent_kind,
 EXISTS(SELECT FROM entity child JOIN document slot ON slot.id=child.id
  WHERE child.entity_type='document' AND child.parent_id=p.id AND slot.role=sqlc.arg(role)::public.authz_creation_context::text)::boolean AS post_slot_occupied
FROM entity e LEFT JOIN post p ON p.id=e.id LEFT JOIN entity containing ON p.id IS NOT NULL AND containing.id=entity_space(e.id)
LEFT JOIN entity_fact frame ON frame.entity_id=p.id AND frame.fact_id='board_framing'
LEFT JOIN post host ON p.content_kind='document' AND host.id=e.parent_id
LEFT JOIN entity_fact host_frame ON host_frame.entity_id=host.id AND host_frame.fact_id='board_framing'
CROSS JOIN entity_type_config cfg CROSS JOIN required
WHERE e.id=sqlc.arg(parent)::uuid AND cfg.entity_type='document'
OFFSET (SELECT count(*) * 0 FROM decisions);

-- name: CreateDocument :one
-- createDocument's write: the entity and its profile through the one creation function, then the document row; a draft's
-- expiry is now plus the validated documents/draft_ttl. A permanent document has no expiry.
WITH created AS MATERIALIZED (
 SELECT create_entity_with_profile('document',sqlc.arg(parent)::uuid,sqlc.narg(handle)::text,sqlc.arg(name)::text,NULL,NULL,
  sqlc.arg(author)::uuid,sqlc.arg(doc_type)::public.authz_entity_kind,p_id=>sqlc.narg(id)::uuid) AS id
)
INSERT INTO document(id,doc_type,role,draft_expires_at,settings)
SELECT created.id,sqlc.arg(doc_type)::public.authz_entity_kind,sqlc.arg(role)::text,
 now()+sqlc.narg(draft_ttl)::interval,COALESCE(sqlc.narg(settings)::jsonb,'{}'::jsonb)
FROM created RETURNING id;

-- name: DocumentCopySource :one
-- createDocument's source document (legacy resolveCopySource): READ by the bound actor, its type, name and content file.
SELECT d.doc_type,public.document_engine(d.doc_type)::text AS engine,p.display_name,d.content_file_id,f.content_hash,f.size,f.mime,f.name,
 COALESCE((SELECT a.allowed FROM public.authz_evaluate(ARRAY[ROW(d.id,'READ'::public.authz_privilege)::public.authz_demand],false)
  AS a(target,privilege,allowed,proofs)),false)::boolean AS readable
FROM document d LEFT JOIN profile p ON p.entity_id=d.id
LEFT JOIN file f ON f.id=d.content_file_id AND public.document_engine(d.doc_type)='yjs'
WHERE d.id=sqlc.arg(id)::uuid;

-- name: PostCopySnapshots :many
-- Native content for the source posts' collaborative slots, with the actor's READ on each in one evaluator call: no byte
-- of an unreadable slot is read.
WITH slots AS MATERIALIZED (
 SELECT d.id,d.doc_type,d.role,f.id AS file_id,f.content_hash,f.size,f.mime,f.name,
  p.allowed_response_types AS response_types,p.response_policy,
  COALESCE((frame.value).string_value,p.content_kind::text,'')::text AS framing
 FROM entity e JOIN document d USING(id) JOIN file f ON f.id=d.content_file_id
 LEFT JOIN post p ON p.id=e.parent_id AND d.role='response_default'
 LEFT JOIN entity_fact frame ON frame.entity_id=p.id AND frame.fact_id='board_framing'
 WHERE e.parent_id=ANY(sqlc.arg(sources)::uuid[]) AND public.document_engine(d.doc_type)='yjs'
  AND (CASE WHEN sqlc.narg(document_kind)::public.authz_entity_kind IS NULL THEN d.role IN ('content','response_default')
            ELSE d.doc_type=sqlc.narg(document_kind)::public.authz_entity_kind END)
), answers AS MATERIALIZED (
 SELECT a.target FROM public.authz_evaluate(ARRAY(SELECT ROW(s.id,'READ'::public.authz_privilege)::public.authz_demand FROM slots s),false)
  AS a(target,privilege,allowed,proofs) WHERE a.allowed
)
SELECT s.id,s.doc_type::text AS doc_type,s.role,s.response_types,s.framing,s.response_policy,s.file_id,s.content_hash,s.size,s.mime,s.name,
 COALESCE(entity_bucket(sqlc.arg(destination)::uuid),'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS bucket,
 EXISTS(SELECT FROM answers a WHERE a.target=s.id)::boolean AS readable
FROM slots s ORDER BY s.id;

-- name: DocumentContentFile :one
-- The type and name of the actor's upload in the parent bucket. Older staged uploads and the parent's attached uploads are both supported.
SELECT f.mime,f.name,
 COALESCE(f.bucket_id=entity_bucket(sqlc.arg(parent)::uuid) AND f.created_by=bound_actor()
  AND (f.attachment_state='never' OR f.owner_entity_id=sqlc.arg(parent)::uuid),false)::boolean AS own_upload
FROM file f WHERE f.id=sqlc.arg(file)::uuid;

-- name: ValidateDocumentBlueprint :exec
-- Reuse the template's canonical structural, artifact and asset-manifest checks before copying the bound file.
SELECT template_body_hash(sqlc.arg(descriptor)::jsonb);

-- name: CaptureDocumentSlots :many
-- Each content and response-default slot of the captured posts with its pinned content (whose format keys
-- every file row carries, artifact_format_valid) and its bound assets: the files the document owns besides its two
-- named carriers, content and preview (as ReleaseUnkeptDocumentFileRefs). READ on the documents
-- in one evaluator call and on the assets in one file read set; one row per slot, or per slot and asset.
WITH slots AS MATERIALIZED (
 SELECT e.parent_id AS post,d.id,d.doc_type,d.role,public.document_engine(d.doc_type)='yjs' AS yjs,d.preview_file_id,d.content_version,
  f.id AS file_id,f.content_hash,f.size,f.mime,f.name,p.display_name AS title,
  parent.allowed_response_types AS response_types,parent.response_policy,
  COALESCE((frame.value).string_value,parent.content_kind::text,'')::text AS framing
 FROM entity e JOIN document d USING(id) LEFT JOIN file f ON f.id=d.content_file_id LEFT JOIN profile p ON p.entity_id=d.id
 LEFT JOIN post parent ON parent.id=e.parent_id AND d.role='response_default'
 LEFT JOIN entity_fact frame ON frame.entity_id=parent.id AND frame.fact_id='board_framing'
 WHERE (e.parent_id=ANY(sqlc.arg(posts)::uuid[]) AND d.role IN ('content','response_default'))
    OR (e.id=ANY(sqlc.arg(posts)::uuid[]) AND d.role='standalone')
), bound AS MATERIALIZED (
 SELECT s.*,a.id AS asset,a.content_hash AS asset_hash,a.size AS asset_size FROM slots s
 LEFT JOIN file a ON a.owner_entity_id=s.id AND a.id IS DISTINCT FROM s.file_id AND a.id IS DISTINCT FROM s.preview_file_id
), documents AS MATERIALIZED (
 SELECT a.target FROM public.authz_evaluate(ARRAY(SELECT ROW(s.id,'READ'::public.authz_privilege)::public.authz_demand FROM slots s),false)
  AS a(target,privilege,allowed,proofs) WHERE a.allowed
), files AS MATERIALIZED (
 SELECT v.id FROM public.file_read_set(bound_actor(),ARRAY(SELECT b.asset FROM bound b WHERE b.asset IS NOT NULL)) AS v(id,can_read) WHERE v.can_read
)
SELECT s.post,s.id,s.doc_type::text AS doc_type,s.role,s.response_types,s.framing,s.response_policy,s.yjs,s.content_version,s.file_id,s.content_hash,s.size,s.mime,s.name,s.title,
 (s.id=ANY(ARRAY(SELECT target FROM documents)))::boolean AS readable,
 s.asset,s.asset_hash,s.asset_size,COALESCE(s.asset=ANY(ARRAY(SELECT id FROM files)),false)::boolean AS asset_readable
FROM bound s ORDER BY s.id,s.asset;

