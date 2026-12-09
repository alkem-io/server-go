-- name: ReadDocumentAttestations :many
-- The read documents' valid attestations and the bound actor's own in any status, as stored, newest first, with their payload files
-- when selected; the page decided READ. Unselected, the file key is NULL and file_pkey is never searched (a join filter would still probe it per row).
SELECT a.subject_entity_id,a.id,t.namespace,t.name,a.subject_hash,a.issuer_actor_id,a.issuer_external,a.format,a.status,a.issued_at,
 a.expires_at,a.verification,a.verified_at,f.id AS payload_id,f.mime AS payload_mime,f.size AS payload_size,
 COALESCE((a.session->>'deadline')::timestamptz<=statement_timestamp(),false)::boolean AS past,
 COALESCE(a.session->'gateway'->>'Status','')::text AS journey,COALESCE(a.session->'gateway'->>'Reason','')::text AS reason
FROM attestation a JOIN attribute_type t ON t.id=a.kind_id LEFT JOIN file f ON f.id=CASE WHEN sqlc.arg(payloads)::boolean THEN a.payload_file_id END
WHERE a.subject_entity_id=ANY(sqlc.arg(subjects)::uuid[]) AND (a.status='valid' OR a.issuer_actor_id=bound_actor())
ORDER BY a.issued_at DESC,a.id DESC;

-- name: ReadAttestation :one
-- One attestation as stored, the same columns as above, with the keys of a pending journey beside it: whether its deadline has passed,
-- by this database's clock, and the journey's own status and reason. Core folds them.
SELECT a.subject_entity_id,a.id,t.namespace,t.name,a.subject_hash,a.issuer_actor_id,a.issuer_external,a.format,a.status,a.issued_at,
 a.expires_at,a.verification,a.verified_at,f.id AS payload_id,f.mime AS payload_mime,f.size AS payload_size,
 COALESCE((a.session->>'deadline')::timestamptz<=statement_timestamp(),false)::boolean AS past,
 COALESCE(a.session->'gateway'->>'Status','')::text AS journey,COALESCE(a.session->'gateway'->>'Reason','')::text AS reason
FROM attestation a JOIN attribute_type t ON t.id=a.kind_id LEFT JOIN file f ON f.id=a.payload_file_id
WHERE a.id=sqlc.arg(id);

-- name: RecordVerification :one
-- verifyAttestation's answer on a still valid attestation.
UPDATE attestation SET verification=sqlc.arg(verification),verified_at=now()
WHERE id=sqlc.arg(id) AND status='valid'
RETURNING verified_at::timestamptz;

-- name: ReadSigningGate :one
-- requestSignature's admission, each check the existing verdict or entitlement read: whether the document's kind
-- declares a signing entitlement, the bound actor's CONTRIBUTE on it, whether it is a template's body, its space holding that
-- entitlement, its bucket and the bound actor's Kratos identity. No row: no document.
SELECT (cfg.options#>>ARRAY['document_types',d.doc_type::text,'signing_entitlement'] IS NOT NULL)::boolean AS signable,
 COALESCE((SELECT v.allowed FROM public.authz_evaluate(ARRAY[ROW(d.id,'CONTRIBUTE'::public.authz_privilege)::public.authz_demand],false)
  v(target,privilege,allowed,proofs)),false)::boolean AS contribute,authoring(d.id)::boolean AS template_body,
 EXISTS(SELECT FROM space_entitlements(entity_space(d.id)) se
  WHERE se.entitlement=cfg.options#>>ARRAY['document_types',d.doc_type::text,'signing_entitlement'])::boolean AS entitled,
 entity_bucket(d.id)::uuid AS bucket,b.external_id AS identity
FROM document d JOIN entity_type_config cfg ON cfg.entity_type=d.entity_type
LEFT JOIN identity_binding b ON b.actor_id=bound_actor() AND b.provider='kratos' AND b.state<>'deleted'
WHERE d.id=sqlc.arg(subject);

-- name: OpenSigningAttempt :one
-- The pending attempt of the bound actor with its deadline, no journey yet: a content signature on a document that still
-- exists (a retired one has no document row, its entity stays as a tombstone); the gateway's store writes the rest.
INSERT INTO attestation(kind_id,subject_entity_id,issuer_actor_id,format,claims,status,session)
SELECT t.id,d.id,bound_actor(),'pades','{}','pending',sqlc.arg(session)
FROM document d CROSS JOIN attribute_type t WHERE d.id=sqlc.arg(subject)::uuid AND t.namespace='trust' AND t.name='content_signature' AND t.kind='attestation'
RETURNING id,issued_at;

-- name: OverdueSigningAttempts :many
-- The attestation family's candidates: pending content signatures past their deadline, keyset-paged by id.
SELECT a.id,COALESCE(a.session->'gateway'->>'Status','')::text AS journey FROM attestation a JOIN attribute_type t ON t.id=a.kind_id
WHERE a.status='pending' AND t.namespace='trust' AND t.name='content_signature'
 AND (a.session->>'deadline')::timestamptz<=statement_timestamp() AND (sqlc.narg(after_id)::uuid IS NULL OR a.id>sqlc.narg(after_id)::uuid)
ORDER BY a.id LIMIT 100;

-- name: ReadSigningJourney :one
-- What the end of a pending attempt takes from its session, single keys only: the session may hold the sealed PDF.
SELECT a.subject_entity_id,COALESCE((a.session->>'previewFileId')::uuid,'00000000-0000-0000-0000-000000000000')::uuid AS preview,COALESCE((a.session->>'resultFileId')::uuid,'00000000-0000-0000-0000-000000000000')::uuid AS result,
 COALESCE(a.session->>'previewHash','')::text AS preview_hash,COALESCE(a.session->'gateway'->>'Evidence','')::text AS evidence
FROM attestation a WHERE a.id=sqlc.arg(id) AND a.status='pending' AND a.session IS NOT NULL;

-- name: EndSigningAttempt :execrows
-- The one write that ends an attempt: pending, the journey and the deadline still as read, and for valid its result's
-- file still there; an attempt already ended, moved on or over its deadline matches nothing.
UPDATE attestation a SET status=sqlc.arg(status),session=NULL,payload_file_id=sqlc.narg(payload),claims=COALESCE(sqlc.narg(claims)::jsonb,a.claims),
 subject_hash=COALESCE(sqlc.narg(subject_hash)::bytea,a.subject_hash),issued_at=CASE WHEN sqlc.arg(status)='valid' THEN now() ELSE a.issued_at END
WHERE a.id=sqlc.arg(id) AND a.status='pending' AND COALESCE(a.session->'gateway'->>'Status','')=sqlc.arg(journey)::text
 AND ((a.session->>'deadline')::timestamptz<=statement_timestamp())=sqlc.arg(past)::boolean
 AND (sqlc.narg(payload)::uuid IS NULL OR EXISTS(SELECT FROM file f WHERE f.id=sqlc.narg(payload)::uuid));

-- name: AttachSigningResult :exec
-- The signed PDF becomes the document's file, in the final transaction.
UPDATE file SET owner_entity_id=sqlc.arg(owner)::uuid,attachment_state='attached' WHERE id=sqlc.arg(id);
