CREATE TEMP TABLE import_posts(
 "ID" uuid PRIMARY KEY,"ParentID" uuid,"Category" text,"SourceProfileID" uuid,
 "Creator" uuid,"PublishedBy" uuid,"CreatorAbsent" boolean NOT NULL,"PublisherAbsent" boolean NOT NULL,
 "CreatedAt" timestamptz NOT NULL,"UpdatedAt" timestamptz NOT NULL,"PublishedAt" timestamptz,
 "LegacyHandle" text,"Status" text NOT NULL CHECK("Status" IN ('draft','published')),
 "SourceKind" text NOT NULL,"ContentKind" text NOT NULL,"ResponseKind" text,
 "ResponsePolicy" jsonb NOT NULL,"ResponseDefaults" jsonb,"CommentsEnabled" boolean,"SortOrder" integer NOT NULL,"Settings" jsonb NOT NULL,
 "WholeDay" boolean,"StartDate" timestamp,"DurationMinutes" integer,"RollUp" boolean NOT NULL,"EventType" text,"Privacy" text,
 "CorePresent" boolean NOT NULL,"Scope" uuid,"Area" text
) ON COMMIT DROP;
INSERT INTO import_posts SELECT * FROM jsonb_populate_recordset(NULL::import_posts,$1::jsonb->0);
-- The coverage area of each post; KB/template-owned posts move to PST14 once placed.
UPDATE import_posts SET "Area"=CASE WHEN "SourceKind"='discussion' THEN 'FOR01' WHEN "SourceKind"='event' THEN 'PST12'
 WHEN "ContentKind" IN ('form','form_response') THEN 'PST11' WHEN "ContentKind"='poll' THEN 'PST10' WHEN "ContentKind"='gallery' THEN 'PST09'
 WHEN "ContentKind" IN ('contributors','spaces') THEN 'PST13' WHEN "ContentKind"='document' THEN 'PST08'
 WHEN "ContentKind" IN ('link','cta') THEN 'PST07' WHEN "SourceKind"='response' THEN 'PST02' ELSE 'PST01' END;
CREATE TEMP TABLE import_post_documents("ID" uuid PRIMARY KEY,"ParentID" uuid,"DocType" text NOT NULL,
 "Role" text NOT NULL,"Settings" jsonb NOT NULL,"Creator" uuid,"CreatorAbsent" boolean NOT NULL,"CreatedAt" timestamptz NOT NULL,
 "UpdatedAt" timestamptz NOT NULL,"SourceProfileID" uuid,"ContentUpdate" text,"Content" text,"LegacyHandle" text,"SourceTable" text NOT NULL,"SourceID" uuid NOT NULL,"Scope" uuid,"Area" text) ON COMMIT DROP;
INSERT INTO import_post_documents SELECT * FROM jsonb_populate_recordset(NULL::import_post_documents,$1::jsonb->1);
UPDATE import_post_documents SET "Area"='PST08';
-- A discussion's parent is the seeded category whose handle is the source category spelling.
UPDATE import_posts p SET "ParentID"=e.id FROM entity e
 WHERE p."SourceKind"='discussion' AND e.entity_type='forum_category' AND e.handle=p."Category";
-- A post or document whose parent is not in the target is refused with its reason, and so is everything under it.
CREATE TEMP TABLE import_post_refused(id uuid PRIMARY KEY,area text NOT NULL,reason text NOT NULL) ON COMMIT DROP;
INSERT INTO import_post_refused SELECT * FROM jsonb_to_recordset($1::jsonb->4) r(id uuid,area text,reason text);
-- A post with no source core (framing, profile or owner) is refused, and so is everything under it (below).
WITH gone AS (DELETE FROM import_posts WHERE NOT "CorePresent" RETURNING "ID","Area")
INSERT INTO import_post_refused SELECT "ID","Area",'source_core_missing' FROM gone;
WITH gone AS (DELETE FROM import_posts p WHERE p."ParentID" IS NULL OR NOT (EXISTS(SELECT FROM entity e WHERE e.id=p."ParentID")
 OR EXISTS(SELECT FROM import_posts q WHERE q."ID"=p."ParentID")) RETURNING "ID",p."Area")
INSERT INTO import_post_refused SELECT "ID","Area",'parent_not_imported' FROM gone;
WITH gone AS (DELETE FROM import_posts p WHERE NOT (EXISTS(SELECT FROM entity e WHERE e.id=p."ParentID")
 OR EXISTS(SELECT FROM import_posts q WHERE q."ID"=p."ParentID")) RETURNING "ID",p."Area")
INSERT INTO import_post_refused SELECT "ID","Area",'parent_not_imported' FROM gone;
WITH gone AS (DELETE FROM import_post_documents d WHERE d."ParentID" IS NULL OR NOT (EXISTS(SELECT FROM entity e WHERE e.id=d."ParentID")
 OR EXISTS(SELECT FROM import_posts q WHERE q."ID"=d."ParentID")) RETURNING "ID")
INSERT INTO import_post_refused SELECT "ID",'PST08','parent_not_imported' FROM gone;
-- A recorded author absent from the source actors keeps its UUID as a parked actor; a source actor that was
-- not imported is a failure, never parked.
CREATE TEMP TABLE import_missing_users ON COMMIT DROP AS
 SELECT DISTINCT a.id,'legacy post author absent'::text reason FROM (
 SELECT "Creator" id FROM import_posts WHERE "CreatorAbsent" UNION SELECT "PublishedBy" FROM import_posts WHERE "PublisherAbsent"
 UNION SELECT "Creator" FROM import_post_documents WHERE "CreatorAbsent") a WHERE a.id IS NOT NULL;
-- Entity triggers are disabled during the import, so the authoring scope cache is written here as the position trigger
-- would: a child inherits its parent's scope (schema.sql trg_authoring_entity); responses sit under callouts.
UPDATE import_posts p SET "Scope"=e.authoring_scope_id FROM entity e WHERE e.id=p."ParentID";
UPDATE import_posts p SET "Scope"=q."Scope" FROM import_posts q WHERE q."ID"=p."ParentID";
UPDATE import_post_documents d SET "Scope"=e.authoring_scope_id FROM entity e WHERE e.id=d."ParentID";
UPDATE import_post_documents d SET "Scope"=q."Scope" FROM import_posts q WHERE q."ID"=d."ParentID";
UPDATE import_posts p SET "Area"='PST14' WHERE p."Scope" IS NOT NULL OR EXISTS(SELECT FROM entity e WHERE e.id=p."ParentID"
 AND e.entity_type='knowledge_base') OR EXISTS(SELECT FROM import_posts q JOIN entity e ON e.id=q."ParentID"
 WHERE q."ID"=p."ParentID" AND e.entity_type='knowledge_base');
UPDATE import_post_documents d SET "Area"=CASE WHEN d."SourceTable"<>'callout_contribution_defaults' AND EXISTS(
 SELECT FROM entity e WHERE e.id=d."ParentID" AND e.entity_type='template') THEN 'TPL01/whiteboard_documents' ELSE 'PST14' END
 WHERE d."Scope" IS NOT NULL OR EXISTS(SELECT FROM import_posts p WHERE p."ID"=d."ParentID" AND p."Area"='PST14');
