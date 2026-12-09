-- The single profile pass has loaded the owners' resolved display names.
INSERT INTO profile(entity_id,display_name,updated_at)
 SELECT r.id,p.display_name,e.updated_at
 FROM room r JOIN entity e ON e.id=r.id JOIN profile p ON p.entity_id=e.parent_id
 WHERE r.kind IN ('comments','updates')
 ON CONFLICT(entity_id) DO UPDATE SET display_name=excluded.display_name,updated_at=excluded.updated_at;
