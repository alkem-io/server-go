WITH scopes AS (
 SELECT m."templatesSetId" set_id, p.id owner_id, 'platform' owner_type
 FROM admitted.platform p JOIN admitted.templates_manager m ON m.id=p."templatesManagerId"
 UNION ALL
 SELECT m."templatesSetId", s.id,'space'
 FROM admitted.space s JOIN admitted.templates_manager m ON m.id=s."templatesManagerId"
 UNION ALL
 SELECT p."templatesSetId",p.id,'innovation_pack' FROM admitted.innovation_pack p
), owners AS (
 SELECT set_id,(array_agg(owner_id))[1] owner_id,min(owner_type) owner_type FROM scopes GROUP BY set_id HAVING count(*)=1
), catalog AS (
 SELECT t.id,o.owner_id,o.owner_type,t."nameID" handle,t."profileId" profile_id,
        t."createdDate" created_at,t."updatedDate" updated_at,
        CASE t.type WHEN 'space' THEN 'space' WHEN 'callout' THEN 'post' WHEN 'whiteboard' THEN 'document'
         WHEN 'post' THEN 'response_default' WHEN 'community-guidelines' THEN 'guidelines'
         WHEN 'classification' THEN 'classification' END kind,
        b.level, t."postDefaultDescription" response_description,
        t."classificationCardinality" cardinality,t."classificationValueSet" classification_values
 FROM admitted.template t LEFT JOIN owners o ON o.set_id=t."templatesSetId"
 LEFT JOIN admitted.template_content_space b ON b.id=t."contentSpaceId"
)
SELECT coalesce(jsonb_agg(to_jsonb(catalog) ORDER BY id),'[]') FROM catalog
