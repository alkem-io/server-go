-- The legacy updatedDate is also entity.updated_at. A document carries the handle its kind declares
-- (entity_type_config document handle_by_kind: whiteboards and memos minted, office documents none).
INSERT INTO entity(id,entity_type,parent_id,handle,authoring_scope_id,created_by,created_at,updated_at)
 SELECT p."ID",'post'::authz_entity_type,p."ParentID",p."LegacyHandle",p."Scope",COALESCE(p."Creator",m.entity_id),p."CreatedAt",p."UpdatedAt"
 FROM import_posts p CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator'
 UNION ALL SELECT d."ID",'document',d."ParentID",d."LegacyHandle",d."Scope",COALESCE(d."Creator",m.entity_id),d."CreatedAt",d."UpdatedAt"
 FROM import_post_documents d CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
-- Legacy reads publishedBy ?? createdBy. An event's timed instants are UTC; an all-day event is the calendar-date pair of
-- its start in the platform timezone setting, end exclusive.
INSERT INTO post(id,content_kind,response_kind,response_policy,response_defaults,sort_order,published_at,published_by,
 starts_at,ends_at,starts_on,ends_on,timezone,roll_up,settings,updated_at)
 SELECT p."ID",p."ContentKind"::authz_entity_kind,p."ResponseKind"::authz_entity_kind,p."ResponsePolicy",p."ResponseDefaults",p."SortOrder",
 p."PublishedAt",CASE WHEN p."PublishedAt" IS NOT NULL THEN COALESCE(p."PublishedBy",e.created_by) ELSE p."PublishedBy" END,
 CASE WHEN NOT p."WholeDay" THEN p."StartDate" AT TIME ZONE 'UTC' END,
 CASE WHEN NOT p."WholeDay" THEN (p."StartDate"+make_interval(mins=>p."DurationMinutes")) AT TIME ZONE 'UTC' END,
 CASE WHEN p."WholeDay" THEN ((p."StartDate" AT TIME ZONE 'UTC') AT TIME ZONE $2::text)::date END,
 CASE WHEN p."WholeDay" THEN (((p."StartDate"+make_interval(mins=>p."DurationMinutes")) AT TIME ZONE 'UTC') AT TIME ZONE $2::text)::date+1 END,
 CASE WHEN NOT p."WholeDay" THEN 'UTC' END,p."RollUp",p."Settings",p."UpdatedAt"
 FROM import_posts p JOIN entity e ON e.id=p."ID";
-- Status is draft_filter, comments_enabled, discussion_privacy and the form's response_readers
-- (members -> member, admins -> admin); the other post facts take their fact_type default.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT p."ID",'post',f.fact_id,f.machine,CASE
 WHEN f.fact_id='draft_filter' THEN ROW('string',NULL,NULL,p."Status")::authz_scalar
 WHEN f.fact_id='comments_enabled' AND p."CommentsEnabled" IS NOT NULL THEN ROW('boolean',p."CommentsEnabled",NULL,NULL)::authz_scalar
 WHEN f.fact_id='discussion_privacy' AND p."Privacy" IS NOT NULL THEN ROW('string',NULL,NULL,p."Privacy")::authz_scalar
 WHEN f.fact_id='response_readers' THEN ROW('string',NULL,NULL,CASE r.visibility WHEN 'members' THEN 'member' WHEN 'admins' THEN 'admin' END)::authz_scalar
 ELSE f.default_value END
 FROM import_posts p JOIN fact_type f ON f.entity_type='post'
 LEFT JOIN jsonb_to_recordset($1::jsonb->3) r(id uuid,visibility text) ON r.id=p."ID"
 WHERE NOT (f.default_value IS NULL) OR f.fact_id='draft_filter' OR (f.fact_id='response_readers' AND r.id IS NOT NULL);
INSERT INTO document(id,doc_type,role,settings,updated_at)
 SELECT "ID","DocType"::authz_entity_kind,"Role","Settings","UpdatedAt" FROM import_post_documents;
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT d."ID",'document',f.fact_id,CASE WHEN d."ContentUpdate" IS NOT NULL THEN ROW('string',NULL,NULL,d."ContentUpdate")::authz_scalar
 ELSE f.default_value END FROM import_post_documents d JOIN fact_type f ON f.entity_type='document' WHERE NOT (f.default_value IS NULL);
-- Shared identities (spine contract): every admitted post and document under its legacy table, owner = its parent.
INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT CASE "SourceKind" WHEN 'response' THEN 'post' WHEN 'contribution' THEN 'callout_contribution' WHEN 'form_response'
 THEN 'callout_form_response' WHEN 'event' THEN 'calendar_event' ELSE "SourceKind" END,"ID","ID","ParentID" FROM import_posts
 UNION ALL SELECT "SourceTable","SourceID","ID","ParentID" FROM import_post_documents;
-- The owner of each source profile's children (tags, references, visuals): a document response's payload profile
-- belongs to the document, not the wrapper post, and a starting board only copies its callout's scalars,
-- so neither is listed here.
INSERT INTO import_profile_source(entity_id,profile_id)
 SELECT "ID","SourceProfileID" FROM import_posts
 WHERE "SourceProfileID" IS NOT NULL AND NOT ("SourceKind"='contribution' AND "ContentKind"='document')
 UNION ALL SELECT "ID","SourceProfileID" FROM import_post_documents WHERE "SourceProfileID" IS NOT NULL AND "Role"<>'response_default';
-- A legacy form response has no profile in either copy; its profile's display name is the generated fixed word 'Response'.
INSERT INTO profile(entity_id,display_name,updated_at) SELECT "ID",'Response',"UpdatedAt" FROM import_posts WHERE "SourceKind"='form_response';
-- Starting boards: the files family turns these decoded snapshots into the document's content file (lead decision 4).
CREATE TEMP TABLE import_document_bytes(document_id uuid PRIMARY KEY,content bytea NOT NULL) ON COMMIT DROP;
INSERT INTO import_document_bytes SELECT "ID",decode("Content",'base64') FROM import_post_documents WHERE "Content" IS NOT NULL;
-- The fixed forum root row carries the source forum's dates.
CREATE TEMP TABLE import_forum ON COMMIT DROP AS WITH updated AS (UPDATE entity e SET created_at=f."CreatedAt",updated_at=f."UpdatedAt"
 FROM jsonb_to_record($1::jsonb->2) f("Count" integer,"CreatedAt" timestamptz,"UpdatedAt" timestamptz)
 WHERE e.entity_type='forum' AND f."Count"=1 RETURNING e.id) SELECT count(*) written FROM updated;
-- One count per coverage area: Read = written + refused; refusals by reason with their source IDs (spine contract).
DECLARE import_posts_report CURSOR FOR WITH rows AS (
 SELECT "Area" area,"ID" id,NULL::text reason FROM import_posts
 UNION ALL SELECT "Area","ID",NULL FROM import_post_documents
 UNION ALL SELECT area,id,reason FROM import_post_refused
), reasons AS (
 SELECT area,jsonb_object_agg(reason,jsonb_build_object('Count',n,'IDs',ids)) refusals FROM (
 SELECT area,reason,count(*) n,jsonb_agg(id ORDER BY id) ids FROM rows WHERE reason IS NOT NULL GROUP BY area,reason) r GROUP BY area
)
SELECT COALESCE(jsonb_object_agg(k,v),'{}') FROM (
 SELECT r.area k,jsonb_build_object('Read',count(*),'Written',count(*) FILTER (WHERE r.reason IS NULL),
 'Skipped',count(*) FILTER (WHERE r.reason IS NOT NULL),'Refusals',COALESCE(max(x.refusals::text)::jsonb,'{}')) v
 FROM rows r LEFT JOIN reasons x ON x.area=r.area GROUP BY r.area
 UNION ALL SELECT 'PST03/source_absent',jsonb_build_object('Read',count(*),'Written',count(*),'AlteredIDs',COALESCE(jsonb_agg(id ORDER BY id),'[]'))
 FROM (SELECT "Creator" id FROM import_posts WHERE "CreatorAbsent" AND "Creator" IS NOT NULL UNION SELECT "PublishedBy" FROM import_posts
 WHERE "PublisherAbsent" AND "PublishedBy" IS NOT NULL UNION SELECT "Creator" FROM import_post_documents WHERE "CreatorAbsent" AND "Creator" IS NOT NULL) a
 UNION ALL SELECT 'PST03/unrecorded_creator',jsonb_build_object('Read',count(*),'Written',count(*),'AlteredIDs',COALESCE(jsonb_agg("ID" ORDER BY "ID"),'[]'))
 FROM import_posts WHERE "Creator" IS NULL
 UNION ALL SELECT 'PST03/unrecorded_publisher',jsonb_build_object('Read',count(*),'Written',count(*),'AlteredIDs',COALESCE(jsonb_agg("ID" ORDER BY "ID"),'[]'))
 FROM import_posts WHERE "PublishedAt" IS NOT NULL AND "PublishedBy" IS NULL
 UNION ALL SELECT 'PST11/profile_generated',jsonb_build_object('Written',count(*),'AlteredIDs',COALESCE(jsonb_agg("ID" ORDER BY "ID"),'[]'))
 FROM import_posts WHERE "SourceKind"='form_response'
 UNION ALL SELECT 'FOR01/forum',jsonb_build_object('Read',f."Count",'Written',(SELECT written FROM import_forum))
 FROM jsonb_to_record($1::jsonb->2) f("Count" integer)) r;
