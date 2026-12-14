-- Every post of the source: callouts of every owner (space, template content space, knowledge base, POST template),
-- their responses (text post, link, document), form responses, calendar events and forum discussions; and every
-- document child (framing/contribution payloads, whiteboard templates).
WITH owner_sets AS (
 SELECT co."calloutsSetId" set_id,s.id owner FROM admitted.space s JOIN admitted.collaboration co ON co.id=s."collaborationId"
 UNION ALL SELECT co."calloutsSetId",t.id FROM admitted.template_content_space t JOIN admitted.collaboration co ON co.id=t."collaborationId"
 UNION ALL SELECT k."calloutsSetId",k.id FROM admitted.knowledge_base k
), collaboration_owners AS (
 SELECT s."collaborationId" collaboration,s.id owner FROM admitted.space s
 UNION ALL SELECT t."collaborationId",t.id FROM admitted.template_content_space t
), callouts AS MATERIALIZED (
 SELECT c.*,COALESCE(o.owner,t.id) parent,f.id framing,f.type framing_type,f."profileId" profile_id,f."linkId" link_id,
 f."whiteboardId" whiteboard_id,f."memoId" memo_id,f."collaboraDocumentId" collabora_id
 FROM admitted.callout c LEFT JOIN owner_sets o ON o.set_id=c."calloutsSetId"
 LEFT JOIN admitted.template t ON t."calloutId"=c.id
 LEFT JOIN admitted.callout_framing f ON f.id=c."framingId"
), payloads AS (
 SELECT w.id,'whiteboard' source_table,'excalidraw' doc_type,w."profileId" profile,w."nameID" handle,w."createdBy" creator,w."createdDate" created,
 w."updatedDate" updated,w."contentUpdatePolicy" policy,'{}'::jsonb settings -- preview: core.preview_settings (files family)
 FROM admitted.whiteboard w
 UNION ALL SELECT m.id,'memo','richtext',m."profileId",m."nameID",m."createdBy",m."createdDate",m."updatedDate",m."contentUpdatePolicy",'{}'
 FROM admitted.memo m
 UNION ALL SELECT d.id,'collabora_document',CASE d."documentType" WHEN 'wordprocessing' THEN 'office_text' WHEN 'spreadsheet' THEN 'office_sheet'
 WHEN 'presentation' THEN 'office_slides' WHEN 'drawing' THEN 'office_drawing' WHEN 'pdf' THEN 'pdf' END,d."profileId",NULL,
 d."createdBy",d."createdDate",d."updatedDate",NULL,jsonb_strip_nulls(jsonb_build_object('original_mime',d."originalMimeType"))
 FROM admitted.collabora_document d
), posts AS (
 SELECT c.id "ID",c.parent "ParentID",NULL::text "Category",c.profile_id "SourceProfileID",c."createdBy" "Creator",
 c."publishedBy" "PublishedBy",c."createdDate" "CreatedAt",c."updatedDate" "UpdatedAt",c."publishedDate" AT TIME ZONE 'UTC' "PublishedAt",
 c."nameID" "LegacyHandle",c.settings->>'visibility' "Status",'callout' "SourceKind",
 CASE c.framing_type WHEN 'none' THEN 'text' WHEN 'link' THEN 'cta' WHEN 'whiteboard' THEN 'document' WHEN 'memo' THEN 'document'
 WHEN 'collabora_document' THEN 'document' WHEN 'media_gallery' THEN 'gallery' WHEN 'poll' THEN 'poll'
 WHEN 'contributors' THEN 'contributors' WHEN 'spaces' THEN 'spaces' WHEN 'form' THEN 'form' END "ContentKind",
 c.settings#>'{contribution,allowedTypes}' "AllowedTypes",
 CASE WHEN c.framing_type='form' THEN 'form_response' ELSE CASE c.settings#>>'{contribution,allowedTypes,0}' WHEN 'post' THEN 'text'
 WHEN 'link' THEN 'link' WHEN 'whiteboard' THEN 'document' WHEN 'memo' THEN 'document' WHEN 'collabora_document' THEN 'document' END END "ResponseKind",
 CASE WHEN fm.id IS NOT NULL THEN jsonb_build_object('accept_new',fm.state='open',
 'max_per_contributor',CASE fm."responseMode" WHEN 'single' THEN to_jsonb(1) WHEN 'multiple' THEN 'null'::jsonb END)
 ELSE jsonb_build_object('accept_new',(c.settings#>>'{contribution,enabled}')::boolean
 AND c.settings#>>'{contribution,canAddContributions}'<>'none',
 'comments_on_responses',(c.settings#>'{contribution,commentsEnabled}'))
 ||CASE WHEN c.settings#>>'{contribution,canAddContributions}' IN ('members','admins')
 THEN jsonb_build_object('who',c.settings#>'{contribution,canAddContributions}') ELSE '{}' END
 ||CASE c.settings#>>'{contribution,allowedTypes,0}'
 WHEN 'whiteboard' THEN '{"allowed_document_types":["excalidraw"]}'::jsonb
 WHEN 'memo' THEN '{"allowed_document_types":["richtext"]}'::jsonb
 WHEN 'collabora_document' THEN '{"allowed_document_types":["office_text","office_sheet","office_slides","office_drawing","pdf"]}'::jsonb
 ELSE '{}' END END "ResponsePolicy",
 CASE WHEN fm.id IS NOT NULL THEN jsonb_build_object('title',fm.title,'description',fm.description,
 'default_collapsed',fm."defaultCollapsed",'questions',fm.questions)
 WHEN d.id IS NOT NULL THEN jsonb_strip_nulls(jsonb_build_object('display_name',d."defaultDisplayName",'description',d."postDescription")) END "ResponseDefaults",
 (c.settings#>>'{framing,commentsEnabled}')::boolean "CommentsEnabled",c."sortOrder" "SortOrder",
 CASE c.framing_type WHEN 'contributors' THEN jsonb_strip_nulls(jsonb_build_object(
 'types',(SELECT jsonb_agg(replace(x,'-','_') ORDER BY o) FROM jsonb_array_elements_text(c.settings#>'{framing,contributors,contributorTypes}') WITH ORDINALITY y(x,o)),
 'default_type',replace(c.settings#>>'{framing,contributors,defaultContributorType}','-','_'),
 'view',c.settings#>'{framing,contributors,defaultView}','map',c.settings#>'{framing,contributors,mapView}',
 'selection',CASE WHEN c.settings#>'{framing,selection,mode}' IS NOT NULL THEN jsonb_build_object('mode',c.settings#>'{framing,selection,mode}') END))
 WHEN 'spaces' THEN jsonb_strip_nulls(jsonb_build_object('card_variant',c.settings#>'{framing,spaces,cardVariant}',
 'selection',CASE WHEN c.settings#>'{framing,selection,mode}' IS NOT NULL THEN jsonb_build_object('mode',c.settings#>'{framing,selection,mode}') END))
 ELSE '{}' END "Settings",
 NULL::boolean "WholeDay",NULL::text "StartDate",NULL::integer "DurationMinutes",false "RollUp",NULL::text "EventType",NULL::text "Privacy",
 c.framing IS NOT NULL "CorePresent"
 FROM callouts c LEFT JOIN admitted.callout_contribution_defaults d ON d.id=c."contributionDefaultsId"
 LEFT JOIN admitted.callout_form fm ON fm."framingId"=c.framing
 UNION ALL -- text responses keep the source post identity and its author/dates
 SELECT p.id,r."calloutId",NULL,p."profileId",p."createdBy",NULL,p."createdDate",p."updatedDate",NULL,p."nameID",'published','response',
 'text','[]',NULL,'{}',NULL,(parent.settings#>>'{contribution,commentsEnabled}')::boolean,r."sortOrder",'{}',NULL,NULL,NULL,false,NULL,NULL,
 p."profileId" IS NOT NULL
 FROM admitted.callout_contribution r JOIN callouts parent ON parent.id=r."calloutId" JOIN admitted.post p ON p.id=r."postId"
 WHERE r.type='post'
 UNION ALL -- link and document responses take the contribution identity; the payload keeps its own
 SELECT r.id,r."calloutId",NULL,COALESCE(l."profileId",x.profile),r."createdBy",NULL,r."createdDate",r."updatedDate",NULL,
 COALESCE(x.handle,lp."displayName",xp."displayName"),'published','contribution',CASE r.type WHEN 'link' THEN 'link' ELSE 'document' END,
 '[]',NULL,'{}',NULL,(parent.settings#>>'{contribution,commentsEnabled}')::boolean,r."sortOrder",'{}',NULL,NULL,NULL,false,NULL,NULL,
 COALESCE(lp.id,xp.id) IS NOT NULL
 FROM admitted.callout_contribution r JOIN callouts parent ON parent.id=r."calloutId"
 LEFT JOIN admitted.link l ON l.id=r."linkId" LEFT JOIN admitted.profile lp ON lp.id=l."profileId"
 LEFT JOIN payloads x ON x.id=COALESCE(r."whiteboardId",r."memoId",r."collaboraDocumentId")
 LEFT JOIN admitted.profile xp ON xp.id=x.profile
 WHERE r.type IN ('link','whiteboard','memo','collabora_document')
 UNION ALL -- form responses (no legacy profile, handle or room): the handle is minted from the generated name 'Response'
 SELECT fr.id,c.id,NULL,NULL,fr."createdBy",NULL,fr."createdDate",fr."updatedDate",NULL,'Response','published','form_response','form_response',
 '[]',NULL,'{}',NULL,NULL,0,'{}',NULL,NULL,NULL,false,NULL,NULL,true
 FROM admitted.callout_form_response fr JOIN admitted.callout_form fm ON fm.id=fr."formId" JOIN callouts c ON c.framing=fm."framingId"
 UNION ALL -- calendar events of every collaboration owner
 SELECT e.id,o.owner,NULL,e."profileId",e."createdBy",NULL,e."createdDate",e."updatedDate",NULL,e."nameID",'published','event','event',
 '[]',NULL,'{}',NULL,NULL,0,'{}',e."wholeDay",to_char(e."startDate",'YYYY-MM-DD"T"HH24:MI:SS.US'),e."durationMinutes",
 e."visibleOnParentCalendar",e.type,NULL,o.owner IS NOT NULL
 FROM admitted.calendar_event e JOIN admitted.timeline t ON t."calendarId"=e."calendarId"
 JOIN admitted.collaboration co ON co."timelineId"=t.id LEFT JOIN collaboration_owners o ON o.collaboration=co.id
 UNION ALL -- forum discussions: text posts under the seeded category with the source category handle
 SELECT d.id,NULL,d.category,d."profileId",d."createdBy",NULL,d."createdDate",d."updatedDate",NULL,d."nameID",'published','discussion','text',
 '[]',NULL,'{}',NULL,NULL,0,'{}',NULL,NULL,NULL,false,NULL,d.privacy,true
 FROM admitted.discussion d
), documents AS (
 SELECT x.id "ID",COALESCE(c.id,r.id,t.id) "ParentID",x.doc_type "DocType",
 CASE WHEN t.id IS NOT NULL THEN 'standalone' ELSE 'content' END "Role",x.settings "Settings",
 x.creator "Creator",x.created "CreatedAt",x.updated "UpdatedAt",x.profile "SourceProfileID",x.policy "ContentUpdate",
 x.handle "LegacyHandle",x.source_table "SourceTable",x.id "SourceID" FROM payloads x LEFT JOIN callouts c ON x.id IN (c.whiteboard_id,c.memo_id,c.collabora_id)
 LEFT JOIN admitted.callout_contribution r ON x.id IN (r."whiteboardId",r."memoId",r."collaboraDocumentId")
 LEFT JOIN admitted.template t ON t."whiteboardId"=x.id
), boards AS ( -- nonempty starting boards: a response_default document under the callout
 SELECT c.id "PostID",d.id "SourceID",c."createdBy" "Creator",c."createdDate" "CreatedAt",c.profile_id "SourceProfileID",d."whiteboardContent" "Content",
 p."displayName" "LegacyHandle" FROM callouts c LEFT JOIN admitted.profile p ON p.id=c.profile_id JOIN admitted.callout_contribution_defaults d ON d.id=c."contributionDefaultsId"
 WHERE NULLIF(d."whiteboardContent",'') IS NOT NULL
), refused AS (
 SELECT id,'orphaned_callout' reason FROM import_classification.callout WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_contribution' FROM import_classification.callout_contribution WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_post' FROM import_classification.post WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_calendar_event' FROM import_classification.calendar_event WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_discussion' FROM import_classification.discussion WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_form_response' FROM import_classification.callout_form_response WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_document' FROM import_classification.whiteboard WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_document' FROM import_classification.memo WHERE class='orphaned'
 UNION ALL SELECT id,'orphaned_document' FROM import_classification.collabora_document WHERE class='orphaned'
)
SELECT jsonb_build_object('Posts',COALESCE((SELECT jsonb_agg(to_jsonb(p)||jsonb_build_object(
 'CreatorAbsent',NOT EXISTS(SELECT FROM public.actor a WHERE a.id=p."Creator"),
 'PublisherAbsent',NOT EXISTS(SELECT FROM public.actor a WHERE a.id=p."PublishedBy")) ORDER BY "SourceKind","ID") FROM posts p),'[]'),
 'Documents',COALESCE((SELECT jsonb_agg(to_jsonb(d)||jsonb_build_object(
 'CreatorAbsent',NOT EXISTS(SELECT FROM public.actor a WHERE a.id=d."Creator")) ORDER BY "ID") FROM documents d),'[]'),
 'Boards',COALESCE((SELECT jsonb_agg(to_jsonb(b) ORDER BY "PostID") FROM boards b),'[]'),
 'Refused',COALESCE((SELECT jsonb_object_agg(reason,ids) FROM (
 SELECT reason,jsonb_agg(id ORDER BY id) ids FROM refused GROUP BY reason) r),'{}'),
 'Forms',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',c.id,'visibility',fm.visibility) ORDER BY c.id)
 FROM callouts c JOIN admitted.callout_form fm ON fm."framingId"=c.framing),'[]'),
 'Forum',(SELECT jsonb_build_object('Count',count(*),'CreatedAt',min("createdDate"),'UpdatedAt',max("updatedDate")) FROM admitted.forum));
