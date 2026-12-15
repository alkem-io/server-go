-- Separate the direct assignment privilege from the grant shared by member offers.
ALTER TABLE public.credential_allowed_role ADD COLUMN direct_grant_privilege public.authz_privilege;

UPDATE public.credential_allowed_role
SET direct_grant_privilege='ASSIGN_VC_FROM_ACCOUNT'
WHERE resource_type='space' AND resource_id IS NULL AND role::text='member'
  AND actor_type=ROW('exact','virtual_contributor')::public.authz_actor_selector
  AND parent_types=ARRAY['platform']::public.authz_entity_type[];
