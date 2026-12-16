-- Platform support decides applications to an organization and cancels its invitations, as an organization admin.
INSERT INTO public.implication (id,target_type,target_kind,target_id,source,output,condition) VALUES
 (147,'membership_request','membership_application',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','GRANT',1),
 (148,'membership_request','membership_application',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','UPDATE',1),
 (149,'membership_request','membership_invitation',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','DELETE',1);
