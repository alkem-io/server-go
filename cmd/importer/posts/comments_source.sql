WITH selected AS (
 SELECT * FROM jsonb_to_recordset(__SELECTED_JSON__::jsonb)
  AS s(post_id uuid, source_kind text)
), posts AS (
 SELECT s.*,CASE s.source_kind WHEN 'callout' THEN c.id WHEN 'response' THEN p.id WHEN 'contribution' THEN response.id
  WHEN 'event' THEN e.id WHEN 'discussion' THEN d.id WHEN 'form_response' THEN f.id END source_id,
  CASE s.source_kind WHEN 'callout' THEN c."commentsId" WHEN 'event' THEN e."commentsId" WHEN 'discussion' THEN d."commentsId"
  ELSE p."commentsId" END source_room_id
 FROM selected s
 LEFT JOIN public.calendar_event e ON s.source_kind='event' AND e.id=s.post_id
 LEFT JOIN public.discussion d ON s.source_kind='discussion' AND d.id=s.post_id
 LEFT JOIN public.callout_form_response f ON s.source_kind='form_response' AND f.id=s.post_id
 LEFT JOIN public.callout c ON s.source_kind='callout' AND c.id=s.post_id
 LEFT JOIN public.post p ON s.source_kind='response' AND p.id=s.post_id
 LEFT JOIN public.callout_contribution response ON s.source_kind='contribution' AND response.id=s.post_id
), selected_rooms AS (
 SELECT DISTINCT source_room_id id FROM posts WHERE source_room_id IS NOT NULL
), owners AS (
 SELECT c."commentsId" room_id,c.id owner_id FROM public.callout c JOIN selected_rooms r ON r.id=c."commentsId"
 UNION ALL SELECT p."commentsId",p.id FROM public.post p JOIN selected_rooms r ON r.id=p."commentsId"
 UNION ALL SELECT c."commentsId",c.id FROM public.calendar_event c JOIN selected_rooms r ON r.id=c."commentsId"
 UNION ALL SELECT d."commentsId",d.id FROM public.discussion d JOIN selected_rooms r ON r.id=d."commentsId"
 UNION ALL SELECT c."updatesId",c.id FROM public.communication c JOIN selected_rooms r ON r.id=c."updatesId"
 UNION ALL SELECT c."roomId",c.id FROM public.conversation c JOIN selected_rooms r ON r.id=c."roomId"
)
SELECT COALESCE(jsonb_agg(jsonb_build_object(
 'post_id',p.post_id,'source_kind',p.source_kind,'source_found',p.source_id IS NOT NULL,
 'source_room_id',p.source_room_id,'source_room_found',r.id IS NOT NULL,
 'source_room_created_at',r."createdDate",'source_room_updated_at',r."updatedDate",'source_room_type',r.type,
 'owners',COALESCE((SELECT jsonb_agg(o.owner_id ORDER BY o.owner_id) FROM owners o WHERE o.room_id=p.source_room_id),'[]'::jsonb))
 ORDER BY p.post_id),'[]'::jsonb)
FROM posts p LEFT JOIN public.room r ON r.id=p.source_room_id;
