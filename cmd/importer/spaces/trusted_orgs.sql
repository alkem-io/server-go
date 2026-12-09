DROP TABLE IF EXISTS pg_temp.import_b_trusted_org;
CREATE TEMP TABLE import_b_trusted_org ON COMMIT DROP AS
 SELECT s.target_id owner_id,s.id source_id,org.id target_id,
 CASE WHEN org.id IS NULL THEN 'missing_trusted_organization' END refusal,
 min(x.ordinality)-1 sort_order
 FROM import_b_space s
 CROSS JOIN LATERAL jsonb_array_elements_text(nullif(s.trusted_orgs,'null')) WITH ORDINALITY x(id,ordinality)
 LEFT JOIN organization org ON org.id=CASE WHEN pg_input_is_valid(x.id,'uuid') THEN x.id::uuid END
 WHERE s.refusal IS NULL
 GROUP BY s.target_id,s.id,x.id,org.id;
INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
 SELECT owner_id,target_id,'trusted_org',sort_order FROM import_b_trusted_org WHERE refusal IS NULL;
