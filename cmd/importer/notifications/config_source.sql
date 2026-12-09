SELECT jsonb_build_object(
 'created',p."createdDate",'updated',p."updatedDate",
 'read',COALESCE(jsonb_array_length(p.settings#>'{integration,iframeAllowedUrls}'),0),
 'values',ARRAY(SELECT DISTINCT jsonb_array_elements_text(p.settings#>'{integration,iframeAllowedUrls}')),
 'security',NULLIF(jsonb_strip_nulls(jsonb_build_object(
   'second_factor_required_for_platform_roles',p.settings#>'{security,secondFactorRequiredForPlatformRoles}',
   'second_factor_required_for_platform_roles_since',p.settings#>'{security,secondFactorRequiredForPlatformRolesSince}')),'{}'::jsonb),
 'blacklist_read',jsonb_array_length(blacklist.source),
 'notification_email_blacklist',ARRAY(
   SELECT lower(btrim(item#>>'{}')) AS address
   FROM jsonb_array_elements(blacklist.source) WITH ORDINALITY x(item,ordinal)
   WHERE jsonb_typeof(item)='string' AND btrim(item#>>'{}') ~ '^[^[:space:]@*]+@[^[:space:]@*]+$'
   GROUP BY 1 ORDER BY min(ordinal) LIMIT 250),
 'markers',COALESCE(p."wellKnownVirtualContributors"->'mappings','[]'),
 'licensing_created',l."createdDate",'licensing_updated',l."updatedDate",
 'tagset_containers',(SELECT count(*) FROM public.tagset_template_set))
FROM admitted.platform p LEFT JOIN admitted.licensing_framework l ON l.id=p."licensingFrameworkId"
CROSS JOIN LATERAL (SELECT COALESCE(NULLIF(p.settings#>'{integration,notificationEmailBlacklist}','null'),'[]') source) blacklist;
