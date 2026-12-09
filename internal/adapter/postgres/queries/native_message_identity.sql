-- name: SetMessageIdentity :execrows
SELECT set_config('app.message_device', sqlc.arg(device)::text, true),
       set_config('app.message_transport', sqlc.arg(transport)::text, true),
       set_config('app.message_client_id', sqlc.arg(client_id)::text, true),
       set_config('app.message_consent_request_id', COALESCE(sqlc.narg(consent_request_id)::uuid::text,''), true)
WHERE bound_actor() = sqlc.arg(actor)::uuid AND bound_requester() = sqlc.arg(requester)::uuid
  AND (nullif(current_setting('app.message_transport',true),'') IS NULL
       OR (current_setting('app.message_device',true)=sqlc.arg(device)::text
           AND current_setting('app.message_transport',true)=sqlc.arg(transport)::text
           AND current_setting('app.message_client_id',true)=sqlc.arg(client_id)::text
           AND current_setting('app.message_consent_request_id',true)=COALESCE(sqlc.narg(consent_request_id)::uuid::text,'')));


-- name: AssertDeviceBinding :exec
SELECT message_assert_device_binding(sqlc.narg(kind_id)::uuid);


-- name: NativeMessageIdentityMatches :one
SELECT COALESCE(bound_actor()=sqlc.arg(actor)::uuid
   AND bound_requester()=sqlc.arg(requester)::uuid
   AND current_setting('app.message_device',true)=sqlc.arg(device)::text
   AND current_setting('app.message_transport',true)=sqlc.arg(transport)::text
   AND current_setting('app.message_client_id',true)=sqlc.arg(client_id)::text
   AND nullif(current_setting('app.message_consent_request_id',true),'')::uuid
       IS NOT DISTINCT FROM sqlc.narg(consent_request_id)::uuid,false)::boolean AS matches;

