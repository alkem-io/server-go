WITH scopes AS (
 SELECT p."templatesManagerId" manager_id,p.id owner_id,'platform' owner_type FROM admitted.platform p
 UNION ALL
 SELECT s."templatesManagerId",s.id,'space' FROM admitted.space s WHERE s."parentSpaceId" IS NULL
), defaults AS (
 SELECT d.id,s.owner_id,s.owner_type,d."templateId" template_id,
  CASE d.type WHEN 'platform-space' THEN 'space_l0' WHEN 'platform-subspace' THEN 'subspace'
   WHEN 'platform-space-tutorials' THEN 'tutorials' WHEN 'platform-subspace-knowledge' THEN 'vc_knowledge'
   WHEN 'space-subspace' THEN 'subspace_default' END slot
 FROM admitted.template_default d LEFT JOIN scopes s ON s.manager_id=d."templatesManagerId"
)
SELECT coalesce(jsonb_agg(to_jsonb(defaults) ORDER BY id),'[]') FROM defaults
