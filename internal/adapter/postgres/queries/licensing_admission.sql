-- name: AssignSpaceBasePlans :exec
SELECT assign_space_base_plans(sqlc.arg(space)::uuid, sqlc.arg(actor)::uuid,
    sqlc.arg(plan)::uuid);
