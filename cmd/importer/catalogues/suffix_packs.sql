-- Reserves source, minted and existing pack handles before reminting in UUID order.
WITH RECURSIVE pending AS (
 SELECT id,parent_id,handle,row_number() OVER (ORDER BY id) pos
 FROM import_b_catalogue WHERE suffix_pack AND refusal IS NULL
), held AS (
 SELECT handle FROM import_b_pack_source_handle
 UNION SELECT handle FROM import_b_catalogue WHERE type='innovation_pack' AND handle IS NOT NULL
 UNION SELECT handle FROM entity WHERE entity_type='innovation_pack' AND handle IS NOT NULL
), assigned(pos,id,handle,used) AS (
 SELECT 0::bigint,NULL::uuid,NULL::text,ARRAY(SELECT handle FROM held)
 UNION ALL
 SELECT p.pos,p.id,h.handle,a.used||h.handle
 FROM assigned a JOIN pending p ON p.pos=a.pos+1
 CROSS JOIN LATERAL (
  -- Each attempt has a distinct suffix, so one more than the occupied and reserved count suffices.
  SELECT c.handle
  FROM generate_series(1,1+cardinality(a.used)+(SELECT count(*)::int FROM reserved_handle)) n(attempt)
  CROSS JOIN LATERAL (SELECT handle_candidate(p.handle,n.attempt) handle) c
  WHERE c.handle<>ALL(a.used) AND handle_allowed('innovation_pack',p.parent_id,c.handle)
  ORDER BY n.attempt LIMIT 1
 ) h
), updated AS (
 UPDATE import_b_catalogue c SET handle=a.handle FROM assigned a JOIN pending p ON p.id=a.id
 WHERE c.id=a.id RETURNING a.pos,c.id,'/innovation-packs/'||p.handle old_path,a.handle new_handle
)
SELECT id,old_path,new_handle FROM updated ORDER BY pos
