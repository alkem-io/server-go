-- alkem-io/server-go#395: an identity's credential types now carry its second factors (totp, webauthn, lookup_secret).
-- Removing the capture bootstrap mark makes the next Core start re-project every identity once (a binding projected before
-- is not initial again, so a change still pending keeps its fact),
-- so a user who set up a second factor before this release shows it without waiting for an identity change.
DELETE FROM public.entity_attribute WHERE entity_id=public.platform_id() AND attribute_type_id=(SELECT id FROM public.attribute_type
 WHERE namespace='identity.capture' AND name='bootstrapped_at' AND kind='setting' AND governs='value');

-- The capture also keeps each second factor with the time it was set up, so a factor added, removed or replaced tells the
-- person; NULL until an identity is first captured, which the walk above does without a notice.
ALTER TABLE public.identity_binding ADD COLUMN second_factors text[];
