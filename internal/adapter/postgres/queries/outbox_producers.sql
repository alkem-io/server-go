-- name: ActivityProducerRoutes :many
SELECT r.kind::text AS kind, r.aggregate_id::uuid AS aggregate_id, r.payload::jsonb AS payload
FROM activity_producer_routes(sqlc.arg(intent)::text, sqlc.arg(subject)::uuid) r;
