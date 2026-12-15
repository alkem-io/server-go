-- NOT02 browser registrations; NOT03 native (iOS/Android) device tokens of the store apps. A token is the device's
-- endpoint on its platform's transport; updatedDate is when the app last registered it.
SELECT jsonb_build_object('subscriptions',COALESCE((SELECT jsonb_agg(to_jsonb(s) ORDER BY id)
 FROM (SELECT id,"userId" AS user_id,endpoint,jsonb_build_object('p256dh',p256dh,'auth',auth) AS keys,
 "userAgent" AS user_agent,status,"lastActiveDate" AT TIME ZONE 'UTC' AS last_active_at,
 "createdDate" AT TIME ZONE 'UTC' AS created_at FROM admitted.push_subscription) s),'[]'::jsonb),
 'native',COALESCE((SELECT jsonb_agg(to_jsonb(t) ORDER BY id)
 FROM (SELECT id,"userId" AS user_id,token,platform,"updatedDate" AT TIME ZONE 'UTC' AS last_active_at,
 "createdDate" AT TIME ZONE 'UTC' AS created_at FROM admitted.device_push_token) t),'[]'::jsonb))
