-- Platform support manages organization roles and cancels organization email invitations.
UPDATE public.credential_allowed_role SET revoke_privilege = 'PLATFORM_SUPPORT_ORG_MEMBERSHIP'
WHERE resource_type = 'organization';
UPDATE public.credential_allowed_role SET grant_privilege = 'PLATFORM_SUPPORT_ORG_MEMBERSHIP'
WHERE resource_type = 'organization' AND role::public.authz_relation IN ('admin', 'owner');
-- Organization admins and owners can be invited; non-user actors hold no organization role.
UPDATE public.credential_allowed_role SET entry_modes = '{invite}'
WHERE resource_type = 'organization' AND role::public.authz_relation IN ('admin', 'owner') AND (actor_type).mode = 'exact';
UPDATE public.credential_allowed_role SET max_holders = 0
WHERE resource_type = 'organization' AND (actor_type).mode = 'any';

-- The invitee rejects an invitation with the privilege that accepts it.
UPDATE public.lifecycle_transition SET privilege = 'ROLESET_ENTRY_ROLE_INVITE_ACCEPT'
WHERE kind = 'membership_request:invitation' AND from_state = 'invited' AND event = 'REJECT';

INSERT INTO public.condition_group (id) VALUES (100);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (231,100,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'organization')::public.authz_scalar]),
 (232,100,'self',DEFAULT,'lifecycle_state',ARRAY[ROW('string',NULL,NULL,'invited')::public.authz_scalar]);
INSERT INTO public.implication (id,target_type,target_kind,target_id,source,output,condition) VALUES
 (145,'membership_request','platform_invitation',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','DELETE',100),
 (146,'organization',DEFAULT,DEFAULT,'GRANT','PLATFORM_SUPPORT_ORG_MEMBERSHIP',DEFAULT);

-- The private space face shows link roles and the member count.
UPDATE public.entity_type_config
SET read_field_privileges = read_field_privileges || ARRAY[
    ROW('core.link_role.bsky', 'READ_META')::public.authz_read_field_privilege,
    ROW('core.link_role.cta', 'READ_META')::public.authz_read_field_privilege,
    ROW('core.link_role.github', 'READ_META')::public.authz_read_field_privilege,
    ROW('core.link_role.guidelines', 'READ_META')::public.authz_read_field_privilege,
    ROW('core.link_role.item', 'READ_META')::public.authz_read_field_privilege,
    ROW('core.link_role.linkedin', 'READ_META')::public.authz_read_field_privilege,
    ROW('core.link_role.reference', 'READ_META')::public.authz_read_field_privilege,
    ROW('core.link_role.website', 'READ_META')::public.authz_read_field_privilege
  ],
  read_meta_fields = read_meta_fields || 'memberCount'::public.authz_read_field
WHERE entity_type = 'space';
