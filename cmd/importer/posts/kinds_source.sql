-- Kind data of the imported posts: poll definitions/options/votes, event types, collection selections, payload links and
-- form answers. Reactions are the
-- rooms family's (one label writer).
WITH selected AS (SELECT post_id id,source_kind FROM jsonb_to_recordset($1::jsonb) s(post_id uuid,source_kind text)),
polls AS (
 SELECT c.id post_id,p.id,p.title,p.status,p.settings,p.deadline,p."updatedDate" used_at FROM selected s JOIN admitted.callout c ON c.id=s.id
 JOIN admitted.callout_framing f ON f.id=c."framingId" JOIN admitted.poll p ON p.id=f."pollId"
), votes AS (
 SELECT v.id,p.post_id,v."createdBy" actor,v."createdDate" created_at,x.option FROM admitted.poll_vote v JOIN polls p ON p.id=v."pollId"
 CROSS JOIN LATERAL jsonb_array_elements_text(v."selectedOptionIds") x(option)
)
SELECT jsonb_build_object(
 'polls',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',id,'post_id',post_id,'used_at',used_at,'settings',jsonb_strip_nulls(jsonb_build_object(
 'question',title,'status',status,'deadline',deadline,'min',settings->'minResponses','max',settings->'maxResponses',
 'results_visibility',settings->'resultsVisibility','results_detail',settings->'resultsDetail',
 'allow_add',settings->'allowContributorsAddOptions'))) ORDER BY id) FROM polls),'[]'),
 'options',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',o.id,'poll',o."pollId",'value',o.text,'sort_order',o."sortOrder",'used_at',o."updatedDate") ORDER BY o.id)
 FROM admitted.poll_option o JOIN polls p ON p.id=o."pollId"),'[]'),
 'votes',COALESCE((SELECT jsonb_agg(to_jsonb(v) ORDER BY id,option) FROM votes v),'[]'),
 'events',COALESCE((SELECT jsonb_agg(jsonb_build_object('post_id',e.id,'value',e.type) ORDER BY e.id)
 FROM admitted.calendar_event e JOIN selected s ON s.id=e.id),'[]'),
 'selections',COALESCE((SELECT jsonb_agg(jsonb_build_object('post_id',c.id,'target',x.target,'sort_order',x.ord-1) ORDER BY c.id,x.ord)
 FROM selected s JOIN admitted.callout c ON c.id=s.id
 CROSS JOIN LATERAL jsonb_array_elements_text(COALESCE(c.settings#>'{framing,selection,selectedIds}','[]')) WITH ORDINALITY x(target,ord)),'[]'),
 'links',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',l.id,'post_id',s.id,'role',CASE WHEN f.id IS NOT NULL THEN 'cta' ELSE 'item' END,
 'uri',l.uri,'title',p."displayName",'description',p.description,'created_at',l."createdDate") ORDER BY l.id)
 FROM selected s LEFT JOIN admitted.callout c ON c.id=s.id AND s.source_kind='callout'
 LEFT JOIN admitted.callout_framing f ON f.id=c."framingId" AND f.type='link'
 LEFT JOIN admitted.callout_contribution r ON r.id=s.id AND s.source_kind='contribution' AND r.type='link'
 JOIN admitted.link l ON l.id=COALESCE(f."linkId",r."linkId") LEFT JOIN admitted.profile p ON p.id=l."profileId"),'[]'),
 'answers',COALESCE((SELECT jsonb_agg(jsonb_build_object('post_id',r.id,'answers',r.answers,'creator',r."createdBy",'at',r."updatedDate") ORDER BY r.id)
 FROM admitted.callout_form_response r JOIN selected s ON s.id=r.id),'[]'));
