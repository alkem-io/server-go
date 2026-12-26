SELECT jsonb_build_object(
 'notification',(SELECT min("triggeredAt") AT TIME ZONE 'UTC' FROM admitted.in_app_notification));
