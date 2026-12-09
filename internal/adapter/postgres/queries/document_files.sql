-- name: CheckFileOccurrenceAccess :one
SELECT access.readable::boolean AS readable,access.owner_readable::boolean AS owner_readable,
 access.matches::bigint AS matches
FROM public.authz_file_occurrence(sqlc.arg(file_id)::uuid,sqlc.narg(owner)::uuid,sqlc.narg(slot)::text)
 AS access(readable,owner_readable,matches);
