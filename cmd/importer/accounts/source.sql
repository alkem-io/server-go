WITH correspondence(credential_type,tier) AS (VALUES
 ('space-license-free','free'),('space-license-plus','plus'),('space-license-premium','premium'),
 ('space-license-enterprise','enterprise'),('account-license-plus','plus'),
 ('space-feature-whiteboard-multi-user','feature'),('space-feature-memo-multi-user','feature'),
 ('space-feature-save-as-template','feature'),('space-feature-virtual-contributors','feature'),
 ('space-feature-office-documents','feature'),('space-feature-memo-signing','feature')
), plans AS (
 SELECT p.id,p.name,p.enabled,p."sortOrder" sort_order,p."requiresContactSupport" requires_contact,
 c.credential_type,c.tier,CASE p.type WHEN 'account-plan' THEN 'account' WHEN 'account-feature-flag' THEN 'account'
 WHEN 'space-plan' THEN 'space' WHEN 'space-feature-flag' THEN 'space' END scope,
 ARRAY(SELECT kind FROM (VALUES('user',p."assignToNewUserAccounts"),('organization',p."assignToNewOrganizationAccounts")) a(kind,assign) WHERE assign) auto_assign_to,
 jsonb_build_object('is_free',p."isFree",'price_per_month',p."pricePerMonth",'trial_enabled',p."trialEnabled",
 'requires_payment_method',p."requiresPaymentMethod") pricing
 FROM admitted.license_plan p LEFT JOIN correspondence c ON c.credential_type=p."licenseCredential"
), rules AS (
 SELECT r->>'credentialType' credential_type,g->>'type' entitlement,CASE WHEN p.scope='account' THEN (g->>'limit')::integer END quantity
 FROM admitted.license_policy policy CROSS JOIN LATERAL jsonb_array_elements(policy."credentialRules") r
 CROSS JOIN LATERAL jsonb_array_elements(r->'grantedEntitlements') g
 LEFT JOIN plans p ON p.credential_type=r->>'credentialType'
), held AS (
 SELECT c.id,c.type credential_type,c."actorId" holder,c."resourceID" source_resource,
 c."createdDate" assigned_at,c.expires AT TIME ZONE 'UTC' expires_at,
 EXISTS(SELECT FROM admitted.credential a WHERE a.id=c.id) admitted
 FROM credential c WHERE c.type IN (SELECT credential_type FROM correspondence)
), accounts AS (
 SELECT id,"baselineLicensePlan" baseline,"externalSubscriptionID" external_ref FROM admitted.account
)
SELECT jsonb_build_object('plans',COALESCE((SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM plans p),'[]'),
 'retired_licenses',(SELECT count(*) FROM license),'retired_license_entitlements',(SELECT count(*) FROM license_entitlement),
 'rules',COALESCE((SELECT jsonb_agg(to_jsonb(r)) FROM rules r),'[]'),
 'held',COALESCE((SELECT jsonb_agg(to_jsonb(h) ORDER BY id) FROM held h),'[]'),
 'accounts',COALESCE((SELECT jsonb_agg(to_jsonb(a) ORDER BY id) FROM accounts a),'[]'));
