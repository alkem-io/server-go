-- A browser session's Matrix sync record resumes for seven days after its last write; the sweep finds the records past
-- that window by kind and last write (#410).
CREATE INDEX idx_eaa_kind_updated ON public.entity_actor_attribute(attribute_type_id, updated_at);

-- An invitation-mail budget keeps one row per budget and scope; a new window restarts its count in place (#412).
DELETE FROM public.message_budget_usage u USING public.message_budget_usage n
WHERE n.budget_id=u.budget_id AND n.scope_id=u.scope_id AND n.window_start>u.window_start;
ALTER TABLE public.message_budget_usage DROP CONSTRAINT message_budget_usage_pkey, ADD PRIMARY KEY (budget_id,scope_id);
DROP INDEX public.message_budget_usage_expiry;

-- Each retention sweep reads its due rows by key (#413).
CREATE INDEX idx_outbox_published ON public.outbox(kind, published_at) WHERE published_at IS NOT NULL;
CREATE INDEX idx_membership_offer_due ON public.membership_request
  ((CASE WHEN state='cancelled' THEN '-infinity'::timestamptz ELSE expires_at END)) WHERE kind='membership_offer';
-- The delivery sweep deletes bounded batches by age: dead letters and sent push rows since their last state change,
-- the other final rows since creation.
CREATE INDEX idx_notification_delivery_done ON public.notification_delivery(state, updated_at)
  WHERE state='dead_letter' OR (state='sent' AND channel='push');
CREATE INDEX idx_notification_delivery_finished ON public.notification_delivery(created_at)
  WHERE state='suppressed' OR (state='sent' AND channel<>'push');
CREATE INDEX idx_push_subscription_status ON public.push_subscription(transport_id, status, last_active_at);
-- Finished AI invocations go once their result can no longer be delivered, oldest first.
CREATE INDEX idx_ai_invocation_finished ON public.ai_invocation(finished_at) WHERE status IN ('done','failed');

-- Every outbox kind declares one lifetime, retention.published_max_age_seconds: a published row lives that long from
-- publication, its broker copy expires that long after the row's creation, and an unpublished row is abandoned then.
-- Ordinary kinds take
-- seven days. The security commands declare null and never expire (outbox-contract, user 2026-10-23): they retry until
-- published, their broker message waits for its consumer, and their row stays for the consumer's source check.
UPDATE public.attribute_type t
SET options=jsonb_set(t.options,'{retention}',COALESCE(t.options->'retention','{}'::jsonb)||'{"published_max_age_seconds":604800}')
FROM (VALUES ('activity','callout.link.added.v1'),('activity','discussion.comment.v1'),('activity','memo.created.v1'),
  ('activity','post.comment.v1'),('activity','subspace.created.v1'),('activity','update.sent.v1'),
  ('activity','whiteboard.content.modified.v1'),('activity','whiteboard.framing.content.modified.v1'),
  ('activity','whiteboard.created.v1'),('collab','reset.v1'),('collab','seed.v1'),('file','copy.v1'),
  ('identity','matrix_device.revoke.v1'),('post','changed.v1'),('document','deleted.v1'),('document','edited.v1'),
  ('document','viewed.v1'),('document','opened.v1'),('entity','changed.v1'),('ai','result.v1'),('search','reindex.v1')
) k(namespace,name)
WHERE t.kind='outbox' AND t.namespace=k.namespace AND t.name=k.name;
UPDATE public.attribute_type
SET options=jsonb_set(options,'{retention}',options->'retention'||'{"published_max_age_seconds":null}')
WHERE kind='outbox' AND namespace='identity' AND name IN ('delete.v1','deactivate.v1','reactivate.v1');
UPDATE public.attribute_type SET options=options-'publish_max_age_seconds' WHERE kind='outbox';

-- Aborted uploads leave uncommitted blob rows; their removal reads them by age (#414).
CREATE INDEX idx_blob_uncommitted ON public.blob(created_at) WHERE NOT committed;
