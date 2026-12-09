-- The top-level space of each scope: walk up through space parents; the walk stops at a non-space parent and where
-- parent_id = id.
CREATE TEMP TABLE import_activity_roots ON COMMIT DROP AS
WITH RECURSIVE up(scope,id,parent_id) AS (
 SELECT e.id,e.id,e.parent_id FROM entity e WHERE e.id IN (SELECT scope FROM import_activity WHERE scope IS NOT NULL)
 UNION ALL SELECT u.scope,p.id,p.parent_id FROM up u JOIN entity p ON p.id=u.parent_id
 WHERE u.parent_id<>u.id AND p.entity_type='space'
)
SELECT DISTINCT ON (scope) scope,id root FROM up u
 WHERE NOT EXISTS(SELECT FROM entity p WHERE p.id=u.parent_id AND p.entity_type='space' AND u.parent_id<>u.id)
 ORDER BY scope,id;
