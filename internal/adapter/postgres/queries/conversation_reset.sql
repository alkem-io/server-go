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
RETURNING binding.agent_id;

-- name: CancelConversationInvocations :exec
UPDATE ai_invocation i SET status='failed',finished_at=binding.reset_at,error='conversation reset'
FROM room_agent binding
WHERE binding.room_id=sqlc.arg(room)::uuid AND i.target_id=binding.room_id
  AND i.agent_id=binding.agent_id AND i.operation='query'
  AND i.created_at<=binding.reset_at AND i.status IN ('pending','running','awaiting_confirmation');

-- name: DeleteConversationReplyContexts :exec
DELETE FROM room_agent_reply WHERE room_id=sqlc.arg(room)::uuid;
