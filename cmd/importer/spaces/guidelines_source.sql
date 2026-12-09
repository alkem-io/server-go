WITH owners AS (
 SELECT 'space' owner_type,s.id owner_id,a."guidelinesId" guidelines_id
 FROM admitted.space s JOIN admitted.space_about a ON a.id=s."aboutId"
 UNION ALL
 SELECT 'template_content_space',s.id,a."guidelinesId"
 FROM admitted.template_content_space s JOIN admitted.space_about a ON a.id=s."aboutId"
 UNION ALL
 SELECT 'template',id,"communityGuidelinesId" FROM admitted.template
), guidelines AS (
 SELECT o.*,p.description,p."updatedDate" updated_at,p.id profile_id,
        (SELECT coalesce(jsonb_agg(jsonb_build_object('id',r.id,'uri',r.uri,'title',r.name,
          'description',r.description,'created_at',r."createdDate") ORDER BY r."createdDate",r.id),'[]')
         FROM admitted.reference r WHERE r."profileId"=p.id) links
 FROM owners o LEFT JOIN admitted.community_guidelines g ON g.id=o.guidelines_id
 LEFT JOIN admitted.profile p ON p.id=g."profileId" WHERE o.guidelines_id IS NOT NULL
)
SELECT coalesce(jsonb_agg(to_jsonb(guidelines) ORDER BY owner_type,owner_id),'[]') FROM guidelines
