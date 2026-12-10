UPDATE import_history h SET rejected=CASE WHEN EXISTS(SELECT FROM import_non_user_actors a WHERE a.id=h.actor_id)
 THEN 'unmapped_sender_kind' ELSE 'unmapped_sender' END
 WHERE h.rejected IS NULL
 AND (EXISTS(SELECT FROM entity e WHERE e.id=h.actor_id)
   OR EXISTS(SELECT FROM import_non_user_actors a WHERE a.id=h.actor_id))
 AND NOT EXISTS(
  SELECT FROM entity e JOIN entity_type_config c USING(entity_type) WHERE e.id=h.actor_id AND c.is_actor);

-- MSG-ELEMENT-THREADS: an event is admitted when its relation target and its explicit m.thread root, each where
-- present, are admitted earlier events of the same room; both are stored as recorded, neither derived from the other.
CREATE TEMP TABLE import_history_admitted ON COMMIT DROP AS
 WITH RECURSIVE refs AS (
  SELECT h.event_id,h.scope_id,h.room_id,h.ordering,r.ref,r.thread_root FROM import_history h
  CROSS JOIN LATERAL (VALUES (h.relation_event,false),(h.root_event,true)) r(ref,thread_root) WHERE r.ref IS NOT NULL
 ), blocked AS (
  SELECT event_id,scope_id FROM import_history WHERE rejected IS NOT NULL
  UNION SELECT r.event_id,r.scope_id FROM refs r WHERE NOT EXISTS(SELECT FROM import_history p
   WHERE (p.event_id,p.room_id)=(r.ref,r.room_id) AND p.ordering<r.ordering
    AND (NOT r.thread_root OR (p.kind IN ('text','media') AND p.root_event IS NULL)))
  UNION SELECT r.event_id,r.scope_id FROM refs r JOIN blocked b ON (b.event_id,b.scope_id)=(r.ref,r.scope_id)
 ), kept AS (
  SELECT h.*,t.id relation_id,root.id reply_root_id
  FROM import_history h
  LEFT JOIN import_history t ON (t.event_id,t.room_id)=(h.relation_event,h.room_id)
  LEFT JOIN import_history root ON (root.event_id,root.room_id)=(h.root_event,h.room_id)
  WHERE NOT EXISTS(SELECT FROM blocked b WHERE (b.event_id,b.scope_id)=(h.event_id,h.scope_id))
 ), merged AS (
  SELECT target_id scope_id FROM import_rooms WHERE refusal IS NULL AND id<>target_id GROUP BY target_id
 ), causal AS (
  -- A skewed timestamp must not place a reply, edit or redaction before its dependency.
  SELECT h.event_id,h.scope_id,h.ts FROM kept h JOIN merged m USING(scope_id)
  UNION SELECT h.event_id,h.scope_id,c.ts FROM causal c
  JOIN refs e ON (e.ref,e.scope_id)=(c.event_id,c.scope_id)
  JOIN kept h ON (h.event_id,h.scope_id)=(e.event_id,e.scope_id) AND c.ts>h.ts
 ), times AS (
  SELECT event_id,scope_id,max(ts) sort_ts FROM causal GROUP BY event_id,scope_id
 ), ordered AS (
  SELECT h.*,row_number() OVER(PARTITION BY h.scope_id ORDER BY t.sort_ts,h.ordering,h.event_id) room_seq
  FROM kept h LEFT JOIN times t USING(event_id,scope_id)
 )
 -- etl.md:65-69: the running maximum implements max(source time, previous native time + 1).
 SELECT o.*,room_seq+max(ts-room_seq) OVER(PARTITION BY scope_id ORDER BY room_seq) native_ts FROM ordered o;

-- Keep the recorded UUID when a missing sender has surviving history.
CREATE TEMP TABLE import_missing_users ON COMMIT DROP AS
 SELECT DISTINCT actor_id id,'legacy message sender absent' reason FROM import_history_admitted
 WHERE NOT EXISTS(SELECT FROM entity e WHERE e.id=actor_id);
