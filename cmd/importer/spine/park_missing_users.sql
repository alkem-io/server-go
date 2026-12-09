WITH missing AS MATERIALIZED (
 SELECT DISTINCT m.id,m.reason,s.source_type,c.id core FROM import_missing_users m
 CROSS JOIN platform_actor_seed s CROSS JOIN entity c
 WHERE s.handle='legacy-unrecorded-creator' AND c.entity_type='service_actor' AND c.handle='core'
 AND NOT EXISTS(SELECT FROM entity e WHERE e.id=m.id)
), entities AS (
 INSERT INTO entity(id,entity_type,parent_id,created_by)
 SELECT id,'parked_actor',platform_id(),core FROM missing RETURNING id
)
INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,reason)
 SELECT m.id,m.source_type,'scrub',now(),m.core,m.reason FROM missing m JOIN entities e USING(id);
DROP TABLE import_missing_users;
