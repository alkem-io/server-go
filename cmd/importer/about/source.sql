WITH owners AS (
 SELECT key::uuid owner,value::uuid profile FROM jsonb_each_text($1::jsonb)
), abouts AS (
 SELECT o.owner,a.* FROM owners o JOIN admitted.space_about a ON a."profileId"=o.profile -- owner ids may be regenerated
), tagsets AS (
 SELECT t.id "ID",o.owner "Owner",t.name "Name",t.type "Type",
 CASE WHEN t.tags='' THEN '{}'::text[] ELSE string_to_array(t.tags,',') END "Tags"
 FROM owners o JOIN admitted.tagset t ON t."profileId"=o.profile
 WHERE lower(t.name)<>'flow-state'
), links AS (
 SELECT r.id "ID",o.owner "Owner",r.name "Title",r.uri "URI",r.description "Description",r."createdDate" "CreatedAt",
 CASE WHEN lower(r.name) IN ('linkedin','bsky','github') THEN lower(r.name) ELSE 'reference' END "Role" -- one link role per network
 FROM owners o JOIN admitted.reference r ON r."profileId"=o.profile

), reference_outcomes AS (
 SELECT k.kind,jsonb_build_object(
 'Read',count(r.id),
 'Written',count(r.id) FILTER (WHERE NOT r.skipped),
 'Skipped',count(r.id) FILTER (WHERE r.skipped),
 'SkippedIDs',COALESCE(array_agg(r.id ORDER BY r.id) FILTER (WHERE r.skipped),'{}'::uuid[])) outcome
 FROM (SELECT DISTINCT value kind FROM jsonb_each_text($2::jsonb)) k
 LEFT JOIN (
  SELECT l."ID" id,$2::jsonb->>l."Owner"::text kind,
  l."Role"<>'reference' AND l."URI"='' skipped FROM links l
 ) r USING(kind)
 GROUP BY k.kind
)
SELECT json_build_object(
 'Profiles',(SELECT coalesce(json_agg(t),'[]') FROM (
 SELECT o.owner "Owner",p."displayName" "Title",p.tagline "Tagline",p.description "Description",
 CASE WHEN loc.id IS NOT NULL THEN jsonb_build_object('city',loc.city,'country',loc.country,'addressLine1',loc."addressLine1",
 'addressLine2',loc."addressLine2",'stateOrProvince',loc."stateOrProvince",'postalCode',loc."postalCode",'geoLocation',loc."geoLocation") END "Location",
 p."updatedDate" "UpdatedAt"
 FROM owners o JOIN admitted.profile p ON p.id=o.profile LEFT JOIN admitted.location loc ON loc.id=p."locationId")t),
 'Purposes',(SELECT coalesce(json_agg(t),'[]') FROM (
 SELECT owner "Owner",why "Why",who "Who","updatedDate" "UpdatedAt" FROM abouts ORDER BY owner)t),
 'Groups',(SELECT coalesce(json_agg(t),'[]') FROM (
 SELECT c.id "ID",a.owner "Owner",c."displayLabel" "Label",c.cardinality "Cardinality",
 c."valueSet" "Values",c."selectedValueIDs" "Selected",c.display "Visible",c."sortOrder" "Order"
 FROM abouts a JOIN admitted.classification_entry c ON c."spaceAboutId"=a.id ORDER BY a.owner,c."sortOrder",c.id)t),
 'Tagsets',(SELECT coalesce(json_agg(t),'[]') FROM tagsets t WHERE lower("Name") NOT IN ('callout-group','organizationroles')),
 'DroppedTags',ARRAY(SELECT "ID" FROM tagsets WHERE lower("Name") IN ('callout-group','organizationroles') ORDER BY "ID"),
 'Links',(SELECT coalesce(json_agg(t ORDER BY t."ID"),'[]') FROM links t),
 'ReferenceOutcomes',(SELECT jsonb_object_agg(kind||'_reference',outcome) FROM reference_outcomes));
