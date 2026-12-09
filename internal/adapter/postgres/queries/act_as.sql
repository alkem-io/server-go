-- core/delegation_grant: the one act-as grant between two actors (USER-DECISIONS-combined DELEGATION: one mechanism,
-- act-as). The row is (entity_id = delegate, actor_id = delegator) and its mask narrows what the delegate may do as the
-- delegator. Its writer is not built yet (after release, BRIEF-act-as-v6 scope amendment); the evaluator reads it.

-- name: ActingSubjectAttribution :one
-- The admitted acting pair's attribution, from the same subject record the evaluator narrows by: no mask is structural
-- agency (an acts_for role), a mask is the explicit grant with its reveal-performer choice (BRIEF-act-as-v4 M3).
SELECT s.mask IS DISTINCT FROM NULL AS via_grant, COALESCE((s.mask).reveal_performer, false)::boolean AS reveal_performer
FROM public.authz_subject_of(sqlc.arg(requester)::uuid, sqlc.arg(effective)::uuid) s;
