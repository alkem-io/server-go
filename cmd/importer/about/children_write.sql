CREATE TEMP TABLE import_about ON COMMIT DROP AS SELECT $1::jsonb->'Children' data;
CREATE TEMP TABLE import_about_tags ON COMMIT DROP AS
 SELECT s.*,uuidv7() set_id FROM import_about a CROSS JOIN LATERAL
 jsonb_to_recordset(a.data->'Tagsets') s("ID" uuid,"Owner" uuid,"Attribute" text,"Values" jsonb);
DO $$ BEGIN IF EXISTS(SELECT FROM import_about_tags s JOIN entity e ON e.id=s."Owner"
 JOIN attribute_type t ON t.namespace='core' AND t.name=s."Attribute"
 WHERE cardinality(t.allowed_entity_types)>0 AND NOT e.entity_type=ANY(t.allowed_entity_types)) THEN
 RAISE EXCEPTION 'profile tagset on an entity type its declared attribute does not apply to'; END IF; END $$;
CREATE TEMP TABLE import_about_values ON COMMIT DROP AS
 SELECT (g->>'ID')::uuid set_id,v->>'id' key,v->>'label' value,position-1 sort_order,uuidv7() id
 FROM import_about a CROSS JOIN LATERAL jsonb_array_elements(a.data->'Groups') g
 CROSS JOIN LATERAL jsonb_array_elements(g->'Values') WITH ORDINALITY x(v,position)
 UNION ALL SELECT s.set_id,position::text,v,position-1,uuidv7() FROM import_about_tags s
 CROSS JOIN LATERAL jsonb_array_elements_text(s."Values") WITH ORDINALITY x(v,position);
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by,updated_at)
 SELECT p."Owner",t.id,jsonb_build_object('why',p."Why",'who',p."Who"),m.entity_id,p."UpdatedAt"
 FROM import_about a CROSS JOIN LATERAL jsonb_to_recordset(a.data->'Purposes') p("Owner" uuid,"Why" text,"Who" text,"UpdatedAt" timestamptz)
 CROSS JOIN attribute_type t CROSS JOIN entity_marker m WHERE t.namespace='core' AND t.name='purpose' AND m.name='legacy-unrecorded-updater';
INSERT INTO choice_set(id,attribute_type_id,owner_entity_id,name,settings)
 SELECT (g->>'ID')::uuid,t.id,(g->>'Owner')::uuid,g->>'Name',
 jsonb_build_object('display_label',g->>'Label','selection',CASE g->>'Cardinality' WHEN 'single-select' THEN 'one' ELSE 'many' END,
 'max',CASE g->>'Cardinality' WHEN 'single-select' THEN 1 END,'visible',g->'Visible','order',g->'Order')
 FROM import_about a CROSS JOIN LATERAL jsonb_array_elements(a.data->'Groups') g CROSS JOIN attribute_type t
 WHERE t.namespace='core' AND t.name='classification';
INSERT INTO choice_set(id,attribute_type_id,owner_entity_id)
 SELECT s.set_id,t.id,s."Owner" FROM import_about_tags s JOIN attribute_type t ON t.namespace='core' AND t.name=s."Attribute";
INSERT INTO choice(id,choice_set_id,value,sort_order,created_by)
 SELECT v.id,v.set_id,v.value,v.sort_order,m.entity_id FROM import_about_values v
 CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
INSERT INTO label(entity_id,value_id,sort_order)
 SELECT (g->>'Owner')::uuid,v.id,position-1 FROM import_about a
 CROSS JOIN LATERAL jsonb_array_elements(a.data->'Groups') g
 CROSS JOIN LATERAL jsonb_array_elements_text(g->'Selected') WITH ORDINALITY x(value,position)
 JOIN import_about_values v ON v.set_id=(g->>'ID')::uuid AND v.key=x.value;
INSERT INTO label(entity_id,value_id,sort_order)
 SELECT s."Owner",v.id,v.sort_order FROM import_about_tags s JOIN import_about_values v USING(set_id);
INSERT INTO link(id,owner_entity_id,role,uri,title,description,created_by,created_at)
 SELECT r."ID",r."Owner",t.id,r."URI",r."Title",r."Description",m.entity_id,r."CreatedAt"
 FROM import_about a CROSS JOIN LATERAL jsonb_to_recordset(a.data->'Links')
 r("ID" uuid,"Owner" uuid,"Role" text,"URI" text,"Title" text,"Description" text,"CreatedAt" timestamptz)
 JOIN attribute_type t ON t.namespace='core.link_role' AND t.name=r."Role"
 CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator'
 AND NOT (r."Role" IN ('linkedin','bsky','github') AND r."URI"=''); -- the per-network roles
