-- NOT02 preserves browser registrations after the user family has admitted the owner.
CREATE TEMP TABLE import_webpush ON COMMIT DROP AS
 SELECT s.*,CASE WHEN u.id IS NULL THEN 'missing_user' WHEN s.status NOT IN ('active','disabled','expired') THEN 'unknown_status' END refusal
 FROM jsonb_to_recordset($1::jsonb->'subscriptions') AS s(id uuid,user_id uuid,endpoint text,keys jsonb,
  user_agent text,status text,last_active_at timestamptz,created_at timestamptz)
 LEFT JOIN "user" u ON u.id=s.user_id;
INSERT INTO push_subscription(id,user_id,transport_id,endpoint,keys,user_agent,status,last_active_at,created_at)
 SELECT id,user_id,(SELECT id FROM attribute_type WHERE namespace='push' AND name='transport.webpush'),
  endpoint,keys,user_agent,status,last_active_at,created_at
 FROM import_webpush WHERE refusal IS NULL;

DECLARE import_push_report CURSOR FOR WITH stats AS (
 SELECT jsonb_build_object('Read',count(*),'Written',count(*) FILTER(WHERE refusal IS NULL),
  'Skipped',count(*) FILTER(WHERE refusal IS NOT NULL),
  'Refusals',COALESCE((SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',c,'IDs',ids))
   FROM (SELECT refusal,count(*) c,jsonb_agg(id ORDER BY id) ids FROM import_webpush
    WHERE refusal IS NOT NULL GROUP BY refusal) reasons),'{}')) tally
 FROM import_webpush
)
SELECT jsonb_build_object('push_subscription',tally,'NOT02',tally,
 'NOT03',jsonb_build_object('Read',jsonb_array_length($1::jsonb->'native'),'Skipped',jsonb_array_length($1::jsonb->'native'),
  'SkippedIDs',$1::jsonb->'native','Refusals',CASE WHEN jsonb_array_length($1::jsonb->'native')>0 THEN jsonb_build_object(
  'native_token_no_lowerer',jsonb_build_object('Count',jsonb_array_length($1::jsonb->'native'),'IDs',$1::jsonb->'native')) ELSE '{}' END))
 FROM stats;
