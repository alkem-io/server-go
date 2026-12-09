-- name: SweepActivityPartitions :exec
SELECT ensure_partitions('activity', 3);

-- name: SweepNotificationPartitions :exec
SELECT ensure_partitions('notification', 3);
