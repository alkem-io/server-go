-- The room owns identity, times and direct/group membership.
WITH conversations AS (
 SELECT c.id conversation_id,c."roomId" id,c."updatedDate" updated_at
 FROM admitted.conversation c
), members AS (
 SELECT m."conversationId" conversation_id,
   jsonb_agg(jsonb_build_object('actor_id',m."actorId",'created_at',m."createdAt") ORDER BY m."actorId") members
 FROM admitted.conversation_membership m GROUP BY m."conversationId"
), mapped AS (
 SELECT c.id,c.conversation_id,NULL::uuid space_id,r."createdDate" created_at,
   greatest(c.updated_at,r."updatedDate") updated_at,r.type,NULLIF(r."displayName",'') display_name,
   COALESCE(m.members,'[]') members
 FROM conversations c LEFT JOIN admitted.room r ON r.id=c.id
 LEFT JOIN members m USING(conversation_id)
 UNION ALL
 SELECT c."updatesId",NULL,s.id,r."createdDate",r."updatedDate",'updates',NULL,'[]'
 FROM admitted.communication c JOIN admitted.community m ON m."communicationId"=c.id
 JOIN admitted.space s ON s."communityId"=m.id LEFT JOIN admitted.room r ON r.id=c."updatesId"
)
SELECT jsonb_build_object('rooms',COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY id) FROM mapped r),'[]'),
 'comments',COALESCE((SELECT jsonb_agg(to_jsonb(c)) FROM (
  SELECT 'calendar_event' family,id,"commentsId" room_id FROM admitted.calendar_event
  UNION ALL SELECT 'discussion',id,"commentsId" FROM admitted.discussion
 ) c),'[]'),
 'reactions',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',r.id,'post_id',r."entityID",
  'actor_id',r."createdBy",'emoji',r.emoji,'created_at',r."updatedDate")) FROM admitted.reaction r),'[]'),
 'non_user_actors',COALESCE((SELECT jsonb_agg(id) FROM public.actor WHERE type<>'user'),'[]'),
 'messaging',(SELECT jsonb_build_object('id',id,'created_at',"createdDate",'updated_at',"updatedDate") FROM admitted.messaging));
