-- Resolve the old agent UUID through the read-only backup correspondence.
WITH bindings AS (
 SELECT r.id room_id,b.key thread_id,b.value->>'externalThreadId' external_ref,
  CASE WHEN pg_input_is_valid(b.value->>'virtualContributorActorID','uuid')
   THEN (b.value->>'virtualContributorActorID')::uuid END source_actor
 FROM admitted.room r CROSS JOIN LATERAL jsonb_each(COALESCE(r."vcData"->'interactionsByThread','{}')) b
)
SELECT COALESCE(jsonb_agg(to_jsonb(t)),'[]') FROM (
 SELECT b.room_id,b.thread_id,b.external_ref,COALESCE(v.id,legacy.id) contributor
 FROM bindings b LEFT JOIN public.virtual_contributor v ON v.id=b.source_actor
 LEFT JOIN LATERAL (
  SELECT min(g.id::text)::uuid id FROM public._agent_backup_virtual_contributor g
  WHERE g."agentId"=b.source_actor HAVING count(DISTINCT g.id)=1
 ) legacy ON true
) t;
