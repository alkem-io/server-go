CREATE TEMP TABLE import_plans(
 id uuid PRIMARY KEY,name text,enabled boolean,sort_order integer,requires_contact boolean,
 credential_type text UNIQUE NOT NULL,tier text,scope authz_entity_type NOT NULL,auto_assign_to authz_entity_type[],pricing jsonb) ON COMMIT DROP;
INSERT INTO import_plans SELECT * FROM jsonb_to_recordset($1::jsonb->'plans') p(
 id uuid,name text,enabled boolean,sort_order integer,requires_contact boolean,
 credential_type text,tier text,scope authz_entity_type,auto_assign_to authz_entity_type[],pricing jsonb);
INSERT INTO license_plan(id,name,enabled,sort_order,requires_contact,tier,scope,auto_assign_to,pricing)
 SELECT id,name,enabled,sort_order,requires_contact,tier,scope,auto_assign_to,pricing FROM import_plans;
CREATE TEMP TABLE import_entitlements(plan_id uuid NOT NULL,entitlement text,quantity integer,scope authz_entity_type NOT NULL,
 CONSTRAINT import_account_quantity_required CHECK(scope<>'account' OR quantity IS NOT NULL)) ON COMMIT DROP;
INSERT INTO import_entitlements
 SELECT p.id,r.entitlement,r.quantity,p.scope
 FROM jsonb_to_recordset($1::jsonb->'rules') r(credential_type text,entitlement text,quantity integer)
 LEFT JOIN import_plans p USING(credential_type);
INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT plan_id,entitlement,quantity FROM import_entitlements;
CREATE TEMP TABLE import_plan_credentials ON COMMIT DROP AS
 SELECT h.*,p.id plan_id,p.scope,e.entity_type target_type,
 row_number() OVER(PARTITION BY holder,h.credential_type,source_resource ORDER BY assigned_at,h.id) duplicate_order,
 CASE WHEN holder IS NULL THEN 'actorless' WHEN NOT admitted THEN 'source_orphan'
 WHEN e.id IS NULL THEN 'unloaded_endpoint' WHEN p.scope='space' AND e.entity_type='account' THEN 'account_held_space'
 WHEN p.scope='space' AND parent.entity_type='space' THEN 'nonroot_space' END skip
 FROM (SELECT h.id,h.credential_type,COALESCE(s.target_id,h.holder) holder,h.source_resource,h.assigned_at,h.expires_at,h.admitted
 FROM jsonb_to_recordset($1::jsonb->'held') h(id uuid,credential_type text,holder uuid,source_resource text,
 assigned_at timestamptz,expires_at timestamptz,admitted boolean)
 -- A space holder is its regenerated target id.
 LEFT JOIN import_entity_ids s ON s.source_table IN ('space','template_content_space') AND s.source_id=h.holder) h
 LEFT JOIN import_plans p USING(credential_type) LEFT JOIN entity e ON e.id=holder LEFT JOIN entity parent ON parent.id=e.parent_id;
ALTER TABLE import_plan_credentials ADD CHECK(skip IS NOT NULL OR (plan_id IS NOT NULL AND scope=target_type));
INSERT INTO plan_assignment(id,plan_id,target_entity_id,assigned_by,assigned_at,expires_at)
 SELECT c.id,c.plan_id,c.holder,m.entity_id,c.assigned_at,c.expires_at FROM import_plan_credentials c
 CROSS JOIN entity_marker m WHERE c.skip IS NULL AND c.duplicate_order=1 AND m.name='legacy-unrecorded-assigner';
CREATE TEMP TABLE import_account_facts ON COMMIT DROP AS SELECT *
 FROM jsonb_to_recordset($1::jsonb->'accounts') a(id uuid,baseline jsonb,external_ref text);
CREATE TEMP TABLE import_baselines(account_id uuid PRIMARY KEY,plan_id uuid DEFAULT uuidv7(),assignment_id uuid DEFAULT uuidv7(),baseline jsonb) ON COMMIT DROP;
INSERT INTO import_baselines(account_id,baseline) SELECT f.id,f.baseline FROM import_account_facts f JOIN account a ON a.id=f.id
 WHERE EXISTS(SELECT FROM jsonb_each(f.baseline) q WHERE q.value::text::integer<>0);
CREATE TEMP TABLE import_baseline_quantities(plan_id uuid,entitlement text,quantity integer NOT NULL) ON COMMIT DROP;
INSERT INTO import_baseline_quantities SELECT b.plan_id,m.entitlement,(b.baseline->>m.source_key)::integer
 FROM import_baselines b CROSS JOIN (VALUES('spaceFree','account-space-free'),('spacePlus','account-space-plus'),
 ('spacePremium','account-space-premium'),('virtualContributor','account-virtual-contributor'),
 ('innovationPacks','account-innovation-pack'),('startingPages','account-innovation-hub')) m(source_key,entitlement);
INSERT INTO license_plan(id,name,scope) SELECT plan_id,'Imported account baseline '||plan_id::text,'account' FROM import_baselines;
INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT * FROM import_baseline_quantities;
INSERT INTO plan_assignment(id,plan_id,target_entity_id,assigned_by)
 SELECT b.assignment_id,b.plan_id,b.account_id,m.entity_id FROM import_baselines b CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-assigner';
CREATE TEMP TABLE import_billing ON COMMIT DROP AS
 SELECT f.id account_id,f.external_ref,COALESCE(
 (SELECT a.id FROM plan_assignment a JOIN import_plans p ON p.id=a.plan_id WHERE a.target_entity_id=f.id AND p.credential_type='account-license-plus'),
 (SELECT a.id FROM plan_assignment a JOIN license_plan p ON p.id=a.plan_id WHERE a.target_entity_id=f.id AND p.name='Base account')) assignment_id
 FROM import_account_facts f JOIN account a ON a.id=f.id WHERE f.external_ref IS NOT NULL;
UPDATE plan_assignment a SET external_ref=b.external_ref FROM import_billing b WHERE a.id=b.assignment_id;
DECLARE import_accounts_report CURSOR FOR SELECT jsonb_build_object(
 'license',jsonb_build_object('Read',($1::jsonb->>'retired_licenses')::bigint),
 'license_entitlement',jsonb_build_object('Read',($1::jsonb->>'retired_license_entitlements')::bigint),
 'license_plan',jsonb_build_object('Read',(SELECT count(*) FROM import_plans),'Written',(SELECT count(*) FROM import_plans)),
 'plan_entitlement',jsonb_build_object('Read',jsonb_array_length($1::jsonb->'rules'),'Written',jsonb_array_length($1::jsonb->'rules')),
 'plan_assignment',jsonb_build_object('Read',(SELECT count(*) FROM import_plan_credentials),
 'Written',(SELECT count(*) FROM import_plan_credentials WHERE skip IS NULL AND duplicate_order=1),
 'Skipped',(SELECT count(*) FROM import_plan_credentials WHERE skip IS NOT NULL),
 'SkippedIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_plan_credentials WHERE skip IS NOT NULL),'[]'),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_plan_credentials WHERE skip IS NULL AND duplicate_order>1),'[]')),
 'plan_assignment/lapsed',jsonb_build_object('Written',(SELECT count(*) FROM import_plan_credentials WHERE skip IS NULL AND duplicate_order=1 AND expires_at<=now()),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_plan_credentials WHERE skip IS NULL AND duplicate_order=1 AND expires_at<=now()),'[]')),
 'account/baseline',jsonb_build_object('Read',(SELECT count(*) FROM import_baselines),'Written',(SELECT count(*) FROM import_baselines),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(account_id ORDER BY account_id) FROM import_baselines),'[]')),
 'import_created_plan/baseline',jsonb_build_object('Written',(SELECT count(*) FROM import_baselines),'AlteredIDs',COALESCE((SELECT jsonb_agg(plan_id ORDER BY account_id) FROM import_baselines),'[]')),
 'import_created_assignment/baseline',jsonb_build_object('Written',(SELECT count(*) FROM import_baselines),'AlteredIDs',COALESCE((SELECT jsonb_agg(assignment_id ORDER BY account_id) FROM import_baselines),'[]')),
 'account/billing',jsonb_build_object('Read',(SELECT count(*) FROM import_billing),'Written',(SELECT count(*) FROM import_billing),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(account_id ORDER BY account_id) FROM import_billing),'[]'))
 )||COALESCE((SELECT jsonb_object_agg('plan_assignment/'||skip,jsonb_build_object('Skipped',n,'SkippedIDs',ids))
 FROM (SELECT skip,count(*) n,jsonb_agg(id ORDER BY id) ids FROM import_plan_credentials WHERE skip IS NOT NULL GROUP BY skip) s),'{}');
