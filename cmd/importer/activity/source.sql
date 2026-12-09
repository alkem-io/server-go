-- Historical activity rows. The subject is the source resource,
-- except callout-link-added, whose resource is the link and whose subject is the link response post (the contribution).
WITH owners AS (
 SELECT "collaborationId" collaboration,id owner FROM admitted.space
 UNION ALL SELECT "collaborationId",id FROM admitted.template_content_space
)
SELECT jsonb_build_object('rows',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',a.id,'row_id',a."rowId",'type',a.type,
 'actor',a."triggeredBy",'absent',NOT EXISTS(SELECT FROM public.actor x WHERE x.id=a."triggeredBy"),'subject',CASE a.type WHEN 'callout-link-added' THEN r.id ELSE a."resourceID" END,
 'scope',o.owner,'message',a."messageID",'visibility',a.visibility AND a.type<>'whiteboard-content-modified',
 'created_at',a."createdDate") ORDER BY a."rowId")
 FROM admitted.activity a LEFT JOIN owners o ON o.collaboration=a."collaborationID"
 LEFT JOIN admitted.callout_contribution r ON a.type='callout-link-added' AND r."linkId"=a."resourceID"),'[]'),
 'orphaned',ARRAY(SELECT id FROM import_classification.activity WHERE class='orphaned' ORDER BY id));
