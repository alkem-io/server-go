-- After the generic profile pass: a document response's wrapper post takes its document's scalars, and a starting
-- board takes its callout's (the children stay on the
-- registered owner). The source title shortening is already applied to the copied name.
CREATE TEMP TABLE import_post_scalars ON COMMIT DROP AS
 SELECT 'PST08/scalar_copies' area,p."ID" entity_id,d."ID" owner FROM import_posts p JOIN import_post_documents d ON d."ParentID"=p."ID"
 WHERE p."SourceKind"='contribution' AND p."ContentKind"='document' AND d."Role"='content'
 UNION ALL SELECT 'PST08/scalar_copies',d."ID",d."ParentID" FROM import_post_documents d WHERE d."Role"='response_default';
CREATE TEMP TABLE import_post_scalar_missing ON COMMIT DROP AS
 SELECT s.area,s.entity_id FROM import_post_scalars s WHERE NOT EXISTS(SELECT FROM profile o WHERE o.entity_id=s.owner);
INSERT INTO profile(entity_id,display_name,tagline,description,location,updated_at)
 SELECT s.entity_id,o.display_name,o.tagline,o.description,o.location,o.updated_at
 FROM import_post_scalars s JOIN profile o ON o.entity_id=s.owner;
CREATE TEMP TABLE import_post_scalar_report ON COMMIT DROP AS
 SELECT s.area,count(*) n,count(m.entity_id) missing,COALESCE(jsonb_agg(s.entity_id ORDER BY s.entity_id) FILTER (WHERE m.entity_id IS NULL),'[]') written,
 COALESCE(jsonb_agg(s.entity_id ORDER BY s.entity_id) FILTER (WHERE m.entity_id IS NOT NULL),'[]') refused
 FROM import_post_scalars s LEFT JOIN import_post_scalar_missing m USING(area,entity_id) GROUP BY s.area;
DECLARE import_post_scalars_report CURSOR FOR SELECT COALESCE(jsonb_object_agg(area,jsonb_build_object('Read',n,'Written',n-missing,
 'Skipped',missing,'Refusals',CASE WHEN missing>0 THEN jsonb_build_object('owner_without_profile',jsonb_build_object('Count',missing,'IDs',refused))
 ELSE '{}' END)),'{}') FROM import_post_scalar_report;
