-- name: ReadDocumentSession :one
-- openDocument (legacy collabora.document.resolver.queries.ts:39-82): the bound actor's READ and UPDATE_CONTENT
-- on the document, its engine and writable flag, its content file, its room mode (multi-user when its space holds the
-- type's declared multi_user_entitlement, legacy whiteboard.service.ts:1114-1134; a document outside a space is single), and the actor's display name (its profile's, a guest's
-- own name as legacy forwarded it, :115-119) and language (the user setting, else the platform default).
WITH decisions AS MATERIALIZED (
 SELECT result.* FROM public.authz_evaluate(ARRAY[
  ROW(sqlc.arg(id)::uuid,'READ'::public.authz_privilege)::public.authz_demand,
  ROW(sqlc.arg(id)::uuid,'UPDATE_CONTENT'::public.authz_privilege)::public.authz_demand
 ],false) AS result(target,privilege,allowed,proofs)
), setting AS (
 SELECT a.entity_id,a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE t.namespace='core' AND t.kind='setting' AND a.entity_id=bound_actor() AND t.name='user_settings'
)
SELECT d.id,public.document_engine(d.doc_type)::text AS engine,d.content_file_id,
 COALESCE((SELECT allowed FROM decisions WHERE target=d.id AND privilege='READ'),false)::boolean AS readable,
 COALESCE((SELECT allowed FROM decisions WHERE target=d.id AND privilege='UPDATE_CONTENT'),false)::boolean AS editable,
 COALESCE((cfg.options#>>ARRAY['document_types',d.doc_type::text,'writable'])::boolean,false)::boolean AS format_writable,
 (d.draft_expires_at IS NOT NULL AND e.created_by=bound_actor())::boolean AS owned_draft,
 EXISTS(SELECT 1 FROM space_entitlements(entity_space(d.id)) se
  WHERE se.entitlement=cfg.options#>>ARRAY['document_types',d.doc_type::text,'multi_user_entitlement'])::boolean AS multi_user,
 COALESCE(actor.display_name,guest.display_name,'')::text AS actor_name,
 COALESCE((SELECT value->>'language' FROM setting WHERE entity_id=bound_actor()),
  sqlc.arg(default_language)::text)::text AS language
FROM document d JOIN entity e ON e.id=d.id CROSS JOIN entity_type_config cfg LEFT JOIN profile actor ON actor.entity_id=bound_actor()
 LEFT JOIN guest ON guest.id=bound_actor()
WHERE d.id=sqlc.arg(id)::uuid AND cfg.entity_type='document'
OFFSET (SELECT count(*) * 0 FROM decisions);

-- name: RenewDocumentDraft :exec
-- The creator's open renews an existing draft by the validated documents/draft_ttl.
UPDATE document d SET draft_expires_at=now()+sqlc.arg(draft_ttl)::interval,updated_at=now()
WHERE d.id=sqlc.arg(id)::uuid AND d.draft_expires_at IS NOT NULL;
