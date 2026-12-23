-- name: ResetConversationContext :one
UPDATE room_agent binding SET external_ref=NULL, reset_at=clock_timestamp()
FROM room r
JOIN entity e ON e.id=r.id
JOIN entity parent ON parent.id=e.parent_id AND parent.entity_type='messaging'
JOIN entity caller ON caller.id=bound_actor() AND caller.entity_type='user'
WHERE binding.room_id=r.id AND r.id=sqlc.arg(room)::uuid AND r.kind='direct'
  AND EXISTS (SELECT FROM agent a WHERE a.id=binding.agent_id AND a.entity_type='virtual_contributor')
  AND r.pair_key=conversation_pair(caller.id,binding.agent_id)
  AND EXISTS (SELECT FROM public.authz_evaluate(
    ARRAY[ROW(r.id,'CONTRIBUTE'::public.authz_privilege)::public.authz_demand],false) v WHERE v.allowed)
RETURNING binding.room_id;

-- name: CancelConversationInvocations :exec
UPDATE ai_invocation i SET status='failed',finished_at=binding.reset_at,error='conversation reset'
FROM room_agent binding
WHERE binding.room_id=sqlc.arg(room)::uuid AND i.target_id=binding.room_id
  AND i.agent_id=binding.agent_id AND i.operation='query'
  AND i.created_at<=binding.reset_at AND i.status IN ('pending','running','awaiting_confirmation');

-- name: DeleteConversationReplyContexts :exec
DELETE FROM room_agent_reply WHERE room_id=sqlc.arg(room)::uuid;

-- name: ClearConversationTimeline :one
-- The room's read markers point into the timeline and go with it (#409).
WITH markers AS (
  DELETE FROM read_marker WHERE room_id=sqlc.arg(room)::uuid
), removed AS (
  DELETE FROM message m WHERE m.scope_id=sqlc.arg(room)::uuid
    AND m.owner_actor_id IS NULL AND m.state_key IS NULL
  RETURNING m.id,m.origin_server_ts,m.kind_id,m.media_file_id,m.media_locator_id
)
SELECT count(*) FILTER (WHERE t.name IN ('text','media') AND NOT message_redacted(removed.id))::integer AS counted,
       coalesce(max(origin_server_ts),0)::bigint AS last_origin_ms,
       ARRAY(SELECT media_file_id FROM removed WHERE media_file_id IS NOT NULL ORDER BY id)::uuid[] AS files,
       ARRAY(SELECT media_locator_id FROM removed WHERE media_locator_id IS NOT NULL ORDER BY id)::uuid[] AS locators
FROM removed JOIN attribute_type t ON t.id=removed.kind_id AND t.namespace='native';

-- name: ResetConversationRoomSummary :exec
UPDATE room SET message_count=greatest(0,message_count-sqlc.arg(counted)::integer),
  last_message_at=CASE WHEN last_message_at>to_timestamp(sqlc.arg(last_origin_ms)::bigint/1000.0) THEN last_message_at END
WHERE id=sqlc.arg(room)::uuid;
