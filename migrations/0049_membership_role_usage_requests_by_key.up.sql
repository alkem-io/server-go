-- The pending-invitation count of membership_role_usage read every child of the resource (posts, callouts, documents) and
-- probed membership_request for each, so a role limit on a large space cost in step with its content (#432's Pi run, a
-- Lead link on the largest space). The request's own type keys the read to the resource's requests
-- (idx_entity_type_parent); the answer is the same, since a request's entity row is always of type membership_request
-- (its entity_type CHECK and its (id, entity_type) key).
CREATE OR REPLACE FUNCTION public.membership_role_usage(p_resource uuid,p_role public.authz_credential_role,
  p_actor_type public.authz_entity_type,p_count_scope public.authz_count_scope,
  p_count_pending boolean,p_exclude_actor uuid DEFAULT NULL,p_exclude_request uuid DEFAULT NULL)
RETURNS bigint LANGUAGE sql STABLE SET search_path=pg_catalog,public AS $$
  SELECT (
    SELECT count(DISTINCT c.actor_id) FROM public.credential c
    JOIN public.entity a ON a.id=c.actor_id
    WHERE c.resource_id=p_resource AND c.role::public.authz_relation=p_role::public.authz_relation
      AND c.actor_id IS DISTINCT FROM p_exclude_actor
      AND (p_count_scope='role'::public.authz_count_scope OR a.entity_type=p_actor_type)
  ) + (
    SELECT count(*) FROM public.membership_request r JOIN public.entity a ON a.id=r.actor_id
    JOIN public.entity re ON re.id=r.id -- the request's parent is its resource; its type keys the read to the requests
    WHERE p_count_pending AND re.entity_type='membership_request' AND re.parent_id=p_resource
      AND r.kind='membership_invitation'::public.authz_entity_kind AND r.state IN ('invited','accepting')
      AND p_role::public.authz_relation=ANY(r.roles::public.authz_relation[])
      AND r.id IS DISTINCT FROM p_exclude_request
      AND (p_exclude_actor IS NULL OR r.actor_id IS DISTINCT FROM p_exclude_actor)
      AND (p_count_scope='role'::public.authz_count_scope OR a.entity_type=p_actor_type)
  )
$$;
