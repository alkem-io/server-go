-- NOT02 preserves browser registrations and NOT03 the store apps' device tokens, after the user family has admitted
-- the owner. A native token keeps working without the app being opened: Core sends to it on transport.apns (ios) or
-- transport.fcm (android), and the app's next registration of the same token is an upsert on the endpoint.
CREATE TEMP TABLE import_webpush ON COMMIT DROP AS
 SELECT s.*,CASE WHEN u.id IS NULL THEN 'missing_user' WHEN s.status NOT IN ('active','disabled','expired') THEN 'unknown_status' END refusal
 FROM jsonb_to_recordset($1::jsonb->'subscriptions') AS s(id uuid,user_id uuid,endpoint text,keys jsonb,
  user_agent text,status text,last_active_at timestamptz,created_at timestamptz)
 LEFT JOIN "user" u ON u.id=s.user_id;
INSERT INTO push_subscription(id,user_id,transport_id,endpoint,keys,user_agent,status,last_active_at,created_at)
 SELECT id,user_id,(SELECT id FROM attribute_type WHERE namespace='push' AND name='transport.webpush'),
  endpoint,keys,user_agent,status,last_active_at,created_at
 FROM import_webpush WHERE refusal IS NULL;
-- No owner check: the classifier keeps a token out of admitted.device_push_token unless its user is admitted
-- (rule device-push-token-user-missing), and the user family writes every admitted user. A missing owner would be an
-- importer defect, which the user_id foreign key reports by failing the import.
CREATE TEMP TABLE import_native ON COMMIT DROP AS
 SELECT t.*,CASE WHEN t.platform NOT IN ('ios','android') THEN 'unknown_platform' END refusal
 FROM jsonb_to_recordset($1::jsonb->'native') AS t(id uuid,user_id uuid,token text,platform text,
  last_active_at timestamptz,created_at timestamptz);
INSERT INTO push_subscription(id,user_id,transport_id,endpoint,status,last_active_at,created_at)
 SELECT n.id,n.user_id,a.id,n.token,'active',n.last_active_at,n.created_at
 FROM import_native n JOIN attribute_type a ON a.namespace='push'
  AND a.name=CASE n.platform WHEN 'ios' THEN 'transport.apns' ELSE 'transport.fcm' END
 WHERE n.refusal IS NULL;

DECLARE import_push_report CURSOR FOR WITH tallies AS (
 SELECT 'web' src,refusal,id FROM import_webpush UNION ALL SELECT 'native',refusal,id FROM import_native
), stats AS (
 SELECT src,jsonb_build_object('Read',count(*),'Written',count(*) FILTER(WHERE refusal IS NULL),
  'Skipped',count(*) FILTER(WHERE refusal IS NOT NULL),
  'Refusals',COALESCE((SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',c,'IDs',ids))
   FROM (SELECT refusal,count(*) c,jsonb_agg(id ORDER BY id) ids FROM tallies r
    WHERE r.src=t.src AND refusal IS NOT NULL GROUP BY refusal) reasons),'{}')) tally
 FROM tallies t GROUP BY src
), empty AS (
 SELECT jsonb_build_object('Read',0,'Written',0,'Skipped',0,'Refusals','{}'::jsonb) tally
)
SELECT jsonb_build_object('push_subscription',web,'NOT02',web,'NOT03',native)
 FROM (SELECT COALESCE((SELECT tally FROM stats WHERE src='web'),(SELECT tally FROM empty)) web,
  COALESCE((SELECT tally FROM stats WHERE src='native'),(SELECT tally FROM empty)) native) r;
