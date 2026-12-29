-- name: SweepNotificationPartitions :exec
SELECT ensure_partitions('notification', 3);
