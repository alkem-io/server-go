CREATE TEMP TABLE import_files ON COMMIT DROP AS
 SELECT * FROM jsonb_to_recordset($1::jsonb->'Files') f(
 "ID" uuid,"Bucket" uuid,"OwnerID" uuid,"Creator" uuid,"CreatorAbsent" boolean,"Name" text,"MIME" text,"CreatedAt" timestamptz,"Metadata" jsonb,"Hash" text,"Size" bigint,"MediaKey" text,"SourceID" uuid,"StagedMedia" boolean,"CorrectedSVGMIME" boolean);
CREATE TEMP TABLE import_file_refs ON COMMIT DROP AS
 SELECT * FROM jsonb_to_recordset($1::jsonb->'References') r(
 "ID" uuid,"Owner" uuid,"File" uuid,"Slot" text,"Alt" text,"Order" integer,"CreatedAt" timestamptz,"Creator" uuid,"Aspect" numeric);
WITH creators AS MATERIALIZED (
 SELECT DISTINCT f."Creator" id,s.source_type,c.id core FROM import_files f
 CROSS JOIN platform_actor_seed s CROSS JOIN entity c
 WHERE s.handle='legacy-unrecorded-creator' AND c.entity_type='service_actor' AND c.handle='core'
 AND f."CreatorAbsent" AND f."Creator" IS NOT NULL AND NOT EXISTS(SELECT FROM entity e WHERE e.id=f."Creator")
), entities AS (
 INSERT INTO entity(id,entity_type,parent_id,created_by)
 SELECT id,'parked_actor',platform_id(),core FROM creators RETURNING id
)
INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,reason)
 SELECT c.id,c.source_type,'scrub',now(),c.core,'legacy file creator absent' FROM creators c JOIN entities e USING(id);
-- Every target is an equal replica; every migrated legacy object and every new blob is a
-- committed blob with its name, written and verified on every target before this statement runs.
INSERT INTO storage_target(name,kind,endpoint,bucket)
 SELECT "Name","Kind","Endpoint",NULLIF("Bucket",'') FROM jsonb_to_recordset($1::jsonb->'Targets')
 t("Name" text,"Kind" text,"Endpoint" text,"Bucket" text);
INSERT INTO blob(content_hash,name,size,committed)
 SELECT decode("Hash",'hex'),"Name","Size",true FROM jsonb_to_recordset($1::jsonb->'Blobs') b("Hash" text,"Name" text,"Size" bigint);
INSERT INTO blob_replica(content_hash,target,state)
 SELECT b.content_hash,t.name,'present' FROM blob b CROSS JOIN storage_target t;
CREATE TEMP TABLE import_file_facts ON COMMIT DROP AS
 SELECT "ID" id,"Bucket" bucket_id,decode("Hash",'hex') content_hash,
 "MIME" mime,"Size" size,"Name" name,
 CASE WHEN "CorrectedSVGMIME" THEN
  (CASE WHEN jsonb_typeof("Metadata")='object' THEN "Metadata"-'_decodeFailed' ELSE '{}'::jsonb END)
   ||jsonb_build_object('format',lower("MIME"),'format_version',1)
 ELSE COALESCE("Metadata",'{}')||CASE WHEN COALESCE("Metadata",'{}') ?| ARRAY['format','format_version'] THEN '{}'::jsonb
 ELSE jsonb_build_object('format',lower("MIME"),'format_version',1) END END content_metadata,
 COALESCE("Creator",m.entity_id) created_by,"CreatedAt" created_at,"StagedMedia" staged_media
 FROM import_files CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
-- Every ordinary legacy file was uploaded into its owner's storage.
INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,created_at,attachment_state)
 SELECT id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,created_at,'attached'
 FROM import_file_facts WHERE NOT staged_media;
-- Every family claims its (owner, file) pairs here; CheckOneOwner sets file.owner_entity_id.
CREATE TEMP TABLE import_file_owners(file_id uuid NOT NULL,owner_id uuid NOT NULL,PRIMARY KEY(file_id,owner_id)) ON COMMIT DROP;
INSERT INTO import_file_owners(owner_id,file_id)
 SELECT r."Owner",r."File" FROM import_file_refs r JOIN file f ON f.id=r."File" ON CONFLICT DO NOTHING;

CREATE TEMP TABLE import_file_slots ON COMMIT DROP AS
 SELECT DISTINCT ON (owner,slot) owner,slot,file_id,alt,aspect
 FROM (
  SELECT r."Owner" owner,r."File" file_id,r."Alt" alt,r."Aspect" aspect,r."Order" position,r."ID" id,
   CASE WHEN r."Slot"='banner_wide' AND EXISTS(SELECT FROM import_documents d WHERE d.document_id=r."Owner" AND d.is_memo)
    THEN 'preview' ELSE r."Slot" END slot
  FROM import_file_refs r JOIN file f ON f.id=r."File"
  WHERE r."Slot" IN ('avatar','banner','banner_wide','card','preview')
 ) source ORDER BY owner,slot,position NULLS LAST,id;

UPDATE file f SET content_metadata=f.content_metadata||jsonb_build_object('imageAspectRatio',v.aspect)
 FROM (SELECT DISTINCT ON (file_id) file_id,aspect FROM import_file_slots
       WHERE slot<>'preview' AND aspect IS NOT NULL ORDER BY file_id,owner,slot) v
 WHERE v.file_id=f.id;

INSERT INTO gallery_item(id,owner_entity_id,file_id,sort_order,alt,display_name,aspect_ratio,created_by,created_at)
 SELECT r."ID",r."Owner",r."File",row_number() OVER(PARTITION BY r."Owner" ORDER BY r."Order" NULLS LAST,r."ID")-1,
 r."Alt",f.name,r."Aspect",COALESCE(r."Creator",m.entity_id),r."CreatedAt"
 FROM import_file_refs r JOIN file f ON f.id=r."File"
 CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator' AND r."Slot"='gallery';

CREATE TEMP TABLE import_file_media ON COMMIT DROP AS
 SELECT DISTINCT "MediaKey" media_key,"ID" file_id,"StagedMedia" staged_media
 FROM import_files WHERE "MediaKey" IS NOT NULL AND "SourceID" IS NULL;

CREATE TEMP TABLE import_bucket_norm ON COMMIT DROP AS
 SELECT s.id,
  ARRAY(SELECT unnest(b.allowed_mime) ORDER BY 1) IS DISTINCT FROM
   ARRAY(SELECT v FROM unnest(s.mime) v WHERE v<>'' ORDER BY 1) mime_differs,
  b.max_file_size IS DISTINCT FROM s.size size_differs
 FROM jsonb_to_recordset($1::jsonb->'Buckets') s(id uuid,target uuid,mime text[],size bigint)
 JOIN storage_bucket b ON b.entity_id=s.target;

CREATE TEMP TABLE import_file_destinations(
 source_id uuid NOT NULL,owner_id uuid NOT NULL,bucket_id uuid NOT NULL,file_id uuid NOT NULL,
 PRIMARY KEY(source_id,owner_id)
) ON COMMIT DROP;
INSERT INTO import_file_destinations(source_id,owner_id,bucket_id,file_id)
 SELECT COALESCE("SourceID","ID"),"OwnerID","Bucket","ID" FROM import_files
 WHERE "OwnerID"<>'00000000-0000-0000-0000-000000000000';

INSERT INTO import_file_owners(owner_id,file_id)
 SELECT u.owner_id,f.id FROM import_file_uses u JOIN import_file_destinations d USING(source_id,owner_id) JOIN file f ON f.id=d.file_id
 WHERE u.carrier_kind='pointer_target' ON CONFLICT DO NOTHING;
