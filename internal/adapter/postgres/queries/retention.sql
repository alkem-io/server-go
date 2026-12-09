-- name: RetentionFamilies :many
-- The declared retention families the sweeper runs (retention_policy).
SELECT family FROM retention_policy ORDER BY family;
