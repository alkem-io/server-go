INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by,updated_at)
 SELECT g.owner_id,t.id,coalesce(to_jsonb(g.description),'null'),m.entity_id,g.updated_at
 FROM import_b_guideline g CROSS JOIN attribute_type t CROSS JOIN entity_marker m
 WHERE g.refusal IS NULL AND (t.namespace,t.name)=('core','guidelines') AND m.name='legacy-unrecorded-updater';
INSERT INTO link(id,owner_entity_id,role,uri,title,description,sort_order,created_by,created_at)
 SELECT r.id,g.owner_id,t.id,r.uri,r.title,r.description,r.ordinality-1,m.entity_id,r.created_at
 FROM import_b_guideline g
 CROSS JOIN LATERAL ROWS FROM(jsonb_to_recordset(g.links) AS (id uuid,uri text,title text,description text,created_at timestamptz))
 WITH ORDINALITY r
 CROSS JOIN attribute_type t CROSS JOIN entity_marker m
 WHERE g.refusal IS NULL AND (t.namespace,t.name)=('core.link_role','guidelines') AND m.name='legacy-unrecorded-creator';
