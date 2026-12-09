-- Catalogued curation of the sealed acceptance copy, before classification.
CREATE TEMP TABLE post_detail_phase_names ON COMMIT DROP AS
 WITH ranked AS (
 SELECT id,"innovationFlowId" flow,"displayName" old_name,"sortOrder" sort_order,
 row_number() OVER(PARTITION BY "innovationFlowId" ORDER BY "sortOrder",id) ordinal,
 row_number() OVER(PARTITION BY "innovationFlowId",casefold(btrim("displayName") COLLATE pg_catalog.pg_unicode_fast)
 ORDER BY "sortOrder",id) duplicate FROM innovation_flow_state WHERE "innovationFlowId" IS NOT NULL)
 SELECT *,CASE WHEN btrim(old_name)='' THEN 'Phase '||ordinal
 WHEN duplicate>1 THEN old_name||' ('||ordinal||')' ELSE old_name END new_name FROM ranked;
CREATE TEMP TABLE post_detail_phase_bindings ON COMMIT DROP AS
 SELECT c.id post,t.id tagset,t.tags old_value,f.id flow,
 match.id matched_state,first.id first_state,
 match.id IS NULL OR strpos(t.tags,',')>0 repaired
 FROM callout c JOIN collaboration co ON co."calloutsSetId"=c."calloutsSetId"
 JOIN innovation_flow f ON f.id=co."innovationFlowId"
 JOIN tagset t ON t."classificationId"=c."classificationId" AND t.name='flow-state'
 LEFT JOIN LATERAL (SELECT n.id FROM post_detail_phase_names n WHERE n.flow=f.id
 AND casefold(btrim(n.old_name) COLLATE pg_catalog.pg_unicode_fast)=casefold(btrim(t.tags) COLLATE pg_catalog.pg_unicode_fast)
 ORDER BY (n.old_name=t.tags) DESC,n.sort_order,n.id LIMIT 1) match ON true
 LEFT JOIN LATERAL (SELECT n.id FROM post_detail_phase_names n WHERE n.flow=f.id
 ORDER BY n.sort_order,n.id LIMIT 1) first ON true;
DO $curation$
BEGIN
 IF (SELECT count(*) FROM post_detail_phase_names WHERE btrim(old_name)='')<>12
 OR (SELECT count(*) FROM (SELECT flow,casefold(btrim(old_name) COLLATE pg_catalog.pg_unicode_fast)
 FROM post_detail_phase_names WHERE btrim(old_name)<>'' GROUP BY 1,2 HAVING count(*)>1) d)<>3
 OR (SELECT count(*) FROM post_detail_phase_bindings WHERE repaired)<>12
 OR (SELECT count(DISTINCT post) FROM post_detail_phase_bindings WHERE repaired)<>12
 OR EXISTS(SELECT FROM post_detail_phase_bindings WHERE repaired AND first_state IS NULL)
 OR EXISTS(SELECT FROM post_detail_phase_names GROUP BY flow,casefold(btrim(new_name) COLLATE pg_catalog.pg_unicode_fast) HAVING count(*)>1) THEN
  RAISE EXCEPTION 'catalogued phase curation classes differ; no source changes applied';
 END IF;
END $curation$;
UPDATE innovation_flow_state s SET "displayName"=n.new_name
 FROM post_detail_phase_names n WHERE s.id=n.id AND n.old_name IS DISTINCT FROM n.new_name;
UPDATE tagset t SET tags=n.new_name FROM post_detail_phase_bindings b
 JOIN post_detail_phase_names n ON n.id=CASE WHEN b.repaired THEN b.first_state ELSE b.matched_state END
 WHERE t.id=b.tagset AND t.tags IS DISTINCT FROM n.new_name;
SELECT jsonb_build_object(
 'phase_names',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',id,'before',old_name,'after',new_name) ORDER BY id)
 FROM post_detail_phase_names WHERE old_name IS DISTINCT FROM new_name),'[]'),
 'post_phase_repairs',COALESCE((SELECT jsonb_agg(jsonb_build_object('post',post,'tagset',tagset,'before',old_value,'stage',first_state) ORDER BY post)
 FROM post_detail_phase_bindings WHERE repaired),'[]'),
 'retagged_renamed_phases',COALESCE((SELECT jsonb_agg(b.tagset ORDER BY b.tagset) FROM post_detail_phase_bindings b
 JOIN post_detail_phase_names n ON n.id=b.matched_state WHERE NOT b.repaired AND b.old_value IS DISTINCT FROM n.new_name),'[]'));
