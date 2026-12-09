-- Resolve original logical files through their actual source buckets.
WITH selected AS MATERIALIZED (
 SELECT * FROM jsonb_to_recordset($1::jsonb) s(family text,source_id uuid,owner uuid,bucket uuid,owner_type text)
), profiles AS (
 SELECT s.owner,s.bucket,s.owner_type,p.id profile,p."storageBucketId" source_bucket
 FROM selected s JOIN admitted.profile p ON p.id=s.source_id WHERE s.family='profile'
), guideline_buckets AS (
 SELECT p."storageBucketId" source_bucket,s.bucket,s.owner
 FROM selected s JOIN admitted.space x ON s.family='space' AND x.id=s.source_id
 JOIN admitted.space_about a ON a.id=x."aboutId" JOIN admitted.community_guidelines g ON g.id=a."guidelinesId"
 JOIN admitted.profile p ON p.id=g."profileId"
 UNION SELECT p."storageBucketId",s.bucket,s.owner
 FROM selected s JOIN admitted.template_content_space x ON s.family='template_content_space' AND x.id=s.source_id
 JOIN admitted.space_about a ON a.id=x."aboutId" JOIN admitted.community_guidelines g ON g.id=a."guidelinesId"
 JOIN admitted.profile p ON p.id=g."profileId"
 UNION SELECT p."storageBucketId",s.bucket,s.owner
 FROM selected s JOIN admitted.template t ON s.family='template' AND t.id=s.source_id
 JOIN admitted.community_guidelines g ON g.id=t."communityGuidelinesId" JOIN admitted.profile p ON p.id=g."profileId"
), aggregators AS (
 SELECT s.*,a."storageAggregatorId" aggregator FROM selected s JOIN admitted.account a ON s.family='account' AND a.id=s.source_id
 UNION ALL SELECT s.*,a."storageAggregatorId" FROM selected s JOIN admitted."user" a ON s.family='user' AND a.id=s.source_id
 UNION ALL SELECT s.*,a."storageAggregatorId" FROM selected s JOIN admitted.organization a ON s.family='organization' AND a.id=s.source_id
 UNION ALL SELECT s.*,a."storageAggregatorId" FROM selected s JOIN admitted.space a ON s.family='space' AND a.id=s.source_id
 UNION ALL SELECT s.*,a."storageAggregatorId" FROM selected s JOIN admitted.platform a ON s.family='platform' AND a.id=s.source_id
 UNION ALL SELECT s.*,a."storageAggregatorId" FROM selected s JOIN admitted.conversation a ON s.family='room' AND a."roomId"=s.source_id
), galleries AS (
 SELECT s.owner,s.bucket,g.id,g."storageBucketId" source_bucket,g."createdBy" creator
 FROM selected s JOIN admitted.callout c ON s.family='callout' AND c.id=s.source_id
 JOIN admitted.callout_framing f ON f.id=c."framingId" JOIN admitted.media_gallery g ON g.id=f."mediaGalleryId"
), room_avatars AS (
 SELECT r.id,s.owner,s.bucket,r."avatarUrl",r."createdDate",NULLIF(btrim(r."displayName"),'') IS NULL nameless
 FROM selected s JOIN admitted.room r ON s.family='room' AND r.id=s.source_id
 WHERE NULLIF(btrim(r."avatarUrl"),'') IS NOT NULL
), buckets AS (
 SELECT source_bucket id,bucket,owner FROM profiles
 UNION SELECT source_bucket,bucket,owner FROM galleries
 UNION SELECT source_bucket,bucket,owner FROM guideline_buckets
 -- storageAggregatorId is the bucket's optional parent. Only directStorageId confers ownership (004:97).
 UNION SELECT a."directStorageId",s.bucket,s.owner FROM aggregators s JOIN admitted.storage_aggregator a ON a.id=s.aggregator
), bucket_map AS (
 SELECT id,min(bucket::text)::uuid bucket,count(DISTINCT bucket) candidates,
  CASE WHEN count(DISTINCT owner)=1 THEN min(owner::text)::uuid END owner
 FROM buckets WHERE id IS NOT NULL GROUP BY id
), visuals AS (
 -- The destination slot maps the visual name. The file name stays the source visual.name.
 SELECT v.id "ID",p.owner "Owner",p.bucket "Bucket",v.uri "URI",CASE v.name WHEN 'whiteboardPreview' THEN 'preview'
  WHEN 'bannerWide' THEN 'banner_wide' WHEN 'mediaGalleryImage' THEN 'gallery' WHEN 'mediaGalleryVideo' THEN 'gallery'
  ELSE v.name END "Slot",v.name "Name",v."alternativeText" "Alt",
  v."sortOrder" "Order",v."createdDate" "CreatedAt",v."aspectRatio" "Aspect",NULL::uuid "Creator",
  (regexp_match(v.uri,'^'||$2))[2]::uuid "File",
  CASE WHEN p.owner_type IN ('user','organization','space') THEN 'FIL01' ELSE 'FIL02/references' END "Area"
 FROM profiles p JOIN admitted.visual v ON v."profileId"=p.profile WHERE NULLIF(v.uri,'') IS NOT NULL
 UNION ALL
 SELECT v.id,g.owner,g.bucket,v.uri,'gallery',v.name,v."alternativeText",v."sortOrder",v."createdDate",v."aspectRatio",g.creator,
  (regexp_match(v.uri,'^'||$2))[2]::uuid,'FIL04'
 FROM galleries g JOIN admitted.visual v ON v."mediaGalleryId"=g.id WHERE NULLIF(v.uri,'') IS NOT NULL
 UNION ALL
 SELECT r.id,r.owner,r.bucket,r."avatarUrl",'avatar','avatar',NULL,NULL,r."createdDate",NULL,NULL,
  (regexp_match(r."avatarUrl",'^'||$2))[2]::uuid,'FIL04'
 FROM room_avatars r WHERE NOT r.nameless
), linked_uploads AS MATERIALIZED (
 SELECT DISTINCT marker[2]::uuid id
 FROM (SELECT uri FROM admitted.link UNION ALL SELECT uri FROM admitted.reference) links
 CROSS JOIN LATERAL regexp_match(links.uri,'^'||$2) marker
), selected_files AS (
 SELECT f.id "ID",b.bucket "Bucket",b.owner "BucketOwner",f."createdBy" "Creator",NOT EXISTS(SELECT FROM public.actor a WHERE a.id=f."createdBy") "CreatorAbsent",
  f."externalID" "Key",f."displayName" "Name",f."mimeType" "MIME",f."createdDate" "CreatedAt",f.content_metadata "Metadata",
  NULLIF(f."externalReference",'') "MediaKey",m.staged_media "StagedMedia",
  CASE WHEN m.staged_media THEN NULL WHEN b.candidates>1 THEN 'ambiguous_source_bucket'
   WHEN b.bucket IS NULL THEN 'unmapped_source_bucket'
   WHEN f."temporaryLocation" AND NOT EXISTS(SELECT FROM visuals v WHERE v."File"=f.id) AND
    NOT EXISTS(SELECT FROM linked_uploads l WHERE l.id=f.id) AND
    NOT EXISTS(SELECT FROM admitted.whiteboard d WHERE d."contentPointer"=f.id::text) AND
    NOT EXISTS(SELECT FROM admitted.memo d WHERE d."contentPointer"=f.id::text) AND
    NOT EXISTS(SELECT FROM admitted.collabora_document d WHERE d."documentId"=f.id) THEN 'unattached_temporary' END "Refusal"
 FROM admitted.file f LEFT JOIN bucket_map b ON b.id=f."storageBucketId"
 -- 004:94–95 retires the staging bucket. D2 places its sent media in the actual room during history import.
 CROSS JOIN LATERAL (SELECT f."storageBucketId"='00000000-0000-4000-8000-000000000013'
   AND NULLIF(f."externalReference",'') IS NOT NULL) m(staged_media)
)
SELECT jsonb_build_object('Files',COALESCE((SELECT jsonb_agg(f ORDER BY "ID") FROM selected_files f),'[]'),
 'NamelessRoomAvatars',(SELECT count(*) FROM room_avatars WHERE nameless),
 'References',COALESCE((SELECT jsonb_agg(t ORDER BY "ID") FROM (
 SELECT v.*,v."File" IS NOT NULL AND NOT EXISTS(SELECT FROM public.file f WHERE f.id=v."File") "Missing",
  -- The first visual in the source sequence keeps the original gallery file.
  v."Slot"='gallery' AND v."File" IS NOT NULL AND row_number() OVER (
   PARTITION BY v."Owner",v."Slot",v."File" ORDER BY v."Order" NULLS LAST,v."ID")>1 "AdditionalGalleryUpload"
 FROM visuals v)t),'[]'),
 'Buckets',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',b.id,'target',m.bucket,'mime',string_to_array(b."allowedMimeTypes",','),
  'size',b."maxFileSize")) FROM bucket_map m JOIN admitted.storage_bucket b ON b.id=m.id WHERE m.candidates=1),'[]'));
