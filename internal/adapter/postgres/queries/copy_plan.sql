-- name: PlanCopy :one
SELECT public.authz_plan_copy(sqlc.arg(parent)::uuid,sqlc.narg(account)::uuid,
 sqlc.arg(mode)::public.authz_copy_mode,sqlc.arg(operation)::public.authz_privilege,
 sqlc.arg(operation_resource)::uuid,sqlc.arg(blueprint)::jsonb,
 sqlc.narg(requested)::public.authz_copy_plan) AS plan;
