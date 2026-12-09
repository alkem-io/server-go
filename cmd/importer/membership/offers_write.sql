-- One courtesy offer per guest-enabled whiteboard: a bearer membership_request (schema.sql:2344-2371) of kind
-- membership_offer on the imported document, guest-contributor, open, expiring cutover (this import) + 30 days, issued by
-- the core service actor. No token is handed out (the legacy /public/whiteboard/<id> route resolves the live offer), so the
-- required token hash is of a discarded random secret.
CREATE TEMP TABLE import_courtesy_offers ON COMMIT DROP AS
 SELECT s.id source_id,m.target_id document_id,uuidv7() id,CASE WHEN m.target_id IS NULL THEN 'unloaded_whiteboard' END refusal
 FROM jsonb_array_elements_text($1::jsonb) x(v) CROSS JOIN LATERAL (SELECT x.v::uuid id) s
 LEFT JOIN import_entity_ids m ON m.source_table='whiteboard' AND m.source_id=s.id;
INSERT INTO entity(id,entity_type,parent_id,created_by,created_at,updated_at)
 SELECT o.id,'membership_request',o.document_id,core.id,now(),now()
 FROM import_courtesy_offers o JOIN entity core ON core.entity_type='service_actor' AND core.handle='core'
 WHERE o.refusal IS NULL;
INSERT INTO membership_request(id,kind,state,machine,roles,token_hash,expires_at)
 SELECT id,'membership_offer','open','membership_request:offer',ARRAY['guest-contributor']::authz_credential_role[],
 sha256(gen_random_bytes(32)),now()+interval '30 days'
 FROM import_courtesy_offers WHERE refusal IS NULL;
-- The lifecycle_state fact beside the state.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT id,'membership_request','lifecycle_state','membership_request:offer',ROW('string',NULL,NULL,'open')::authz_scalar FROM import_courtesy_offers WHERE refusal IS NULL;
