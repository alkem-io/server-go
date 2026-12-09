SELECT jsonb_build_object(
 'activity',(SELECT min("createdDate") FROM admitted.activity),
 'notification',(SELECT min("triggeredAt") AT TIME ZONE 'UTC' FROM admitted.in_app_notification));
