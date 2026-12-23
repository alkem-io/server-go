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
CREATE INDEX idx_notification_delivery_done ON public.notification_delivery(state, updated_at)
  WHERE state IN ('sent','suppressed','dead_letter');
CREATE INDEX idx_push_subscription_status ON public.push_subscription(status, last_active_at);

-- Aborted uploads leave uncommitted blob rows; their removal reads them by age (#414).
CREATE INDEX idx_blob_uncommitted ON public.blob(created_at) WHERE NOT committed;
