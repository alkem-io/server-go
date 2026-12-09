DO $preparation$
DECLARE affected uuid[]; misplaced uuid[]; children uuid[]; deep uuid[]; detached uuid[]; definitions uuid[];
 before_held text; removed_plans uuid[]; plan_count bigint;
 outcome refcursor := 'import_preparation';
BEGIN
 WITH RECURSIVE chain(id,root,depth) AS (
  SELECT id,id,0 FROM space WHERE "parentSpaceId" IS NULL
  UNION ALL SELECT s.id,c.root,c.depth+1 FROM space s JOIN chain c ON c.id=s."parentSpaceId")
 SELECT COALESCE(array_agg(s.id ORDER BY s.id),'{}') INTO affected FROM space s LEFT JOIN chain c ON c.id=s.id
 WHERE c.id IS NULL OR s.level<>c.depth OR (s.level>0 AND s."levelZeroSpaceID" IS DISTINCT FROM c.root);
 SELECT array_agg(s.id ORDER BY s.id) INTO misplaced FROM space s JOIN space p ON p.id=s."parentSpaceId"
 JOIN space r ON r.id=p."parentSpaceId" WHERE s.level=0 AND p.level=1 AND r.level=0 AND r."parentSpaceId" IS NULL;
 SELECT array_agg(s.id ORDER BY s.id) INTO children FROM space s
 WHERE s."parentSpaceId"=ANY(misplaced) AND s.level=1 AND s."levelZeroSpaceID"=s."parentSpaceId";
 SELECT array_agg(s.id ORDER BY s.id) INTO deep FROM space s JOIN space p ON p.id=s."parentSpaceId"
 JOIN space l1 ON l1.id=p."parentSpaceId" JOIN space r ON r.id=l1."parentSpaceId"
 WHERE s.level=2 AND p.level=2 AND l1.level=1 AND r.level=0 AND r."parentSpaceId" IS NULL;
 -- SPC01: a detached L1 attaches to its recorded hosted L0.
 SELECT array_agg(s.id ORDER BY s.id) INTO detached FROM space s JOIN space r ON r.id=s."levelZeroSpaceID"
 JOIN account a ON a.id=r."accountId"
 WHERE s.level=1 AND s."parentSpaceId" IS NULL AND r.level=0 AND r."parentSpaceId" IS NULL;
 IF affected IS DISTINCT FROM ARRAY(SELECT unnest(misplaced||children||deep||detached) ORDER BY 1) THEN
  SELECT '{}','{}','{}','{}','{}' INTO affected,misplaced,children,deep,detached;
 END IF;
 WITH owned AS (
  SELECT r.id,s.id owner,r.name,r.credential,count(*) OVER(PARTITION BY r.id) owner_count
  FROM space s JOIN community c ON c.id=s."communityId" JOIN role r ON r."roleSetId"=c."roleSetId")
 SELECT COALESCE(array_agg(id ORDER BY id),'{}') INTO definitions FROM owned
 WHERE owner_count=1 AND jsonb_typeof(credential->'resourceID')='string'
 AND credential->>'resourceID' IS DISTINCT FROM owner::text
 AND credential->>'type'=CASE name WHEN 'admin' THEN 'space-admin' WHEN 'member' THEN 'space-member' WHEN 'lead' THEN 'space-lead' END;
 SELECT md5(string_agg(to_jsonb(c)::text,E'\n' ORDER BY id)) INTO before_held FROM credential c;
 UPDATE space s SET "parentSpaceId"=CASE WHEN s.id=ANY(misplaced) THEN NULL ELSE p."parentSpaceId" END
 FROM space p WHERE p.id=s."parentSpaceId" AND (s.id=ANY(misplaced) OR s.id=ANY(deep));
 UPDATE space SET "parentSpaceId"="levelZeroSpaceID" WHERE id=ANY(detached);
 UPDATE role r SET credential=jsonb_set(r.credential,'{resourceID}',to_jsonb(s.id::text),false)
 FROM space s JOIN community c ON c.id=s."communityId" WHERE r."roleSetId"=c."roleSetId" AND r.id=ANY(definitions);
 SELECT count(*) INTO plan_count FROM license_plan;
 WITH removed AS (DELETE FROM license_plan WHERE name='SPACE_FEATURE_VIRTUAL_CONTIBUTORS' RETURNING id)
 SELECT COALESCE(array_agg(id ORDER BY id),'{}') INTO removed_plans FROM removed;
 IF before_held IS DISTINCT FROM (SELECT md5(string_agg(to_jsonb(c)::text,E'\n' ORDER BY id)) FROM credential c) THEN
  RAISE EXCEPTION 'source preparation changed the Held credential bag';
 END IF;
 OPEN outcome FOR SELECT jsonb_build_object('space',jsonb_build_object('Read',cardinality(affected),'AlteredIDs',affected),
  'role',jsonb_build_object('Read',cardinality(definitions),'Written',cardinality(definitions),'AlteredIDs',definitions),
  'handle/served_url',jsonb_build_object('AlteredIDs',deep),
  'license_plan/preparation',jsonb_build_object('Read',plan_count,'Written',plan_count-cardinality(removed_plans),
   'Skipped',cardinality(removed_plans),'SkippedIDs',removed_plans));
END $preparation$;
