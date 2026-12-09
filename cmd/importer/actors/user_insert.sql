CREATE TEMP TABLE import_users ON COMMIT DROP AS SELECT * FROM jsonb_to_recordset($1::jsonb->0)
 u("ID" uuid,"AccountID" uuid,"CreatedAt" timestamptz,"AccountCreatedAt" timestamptz,
 "FirstName" text,"LastName" text,"Email" text,"Phone" text,"AuthenticationID" uuid,"LegacyHandle" text,
 "Settings" jsonb,"Contact" boolean,"EmailContact" boolean,"Capabilities" text[],
 "ServiceProfile" boolean,"Notification" jsonb,"UpdatedAt" timestamptz,"AccountUpdatedAt" timestamptz);
INSERT INTO entity(id,entity_type,parent_id,handle,created_by,created_at,updated_at)
 SELECT "ID",'user',platform_id(),"LegacyHandle",m.entity_id,"CreatedAt","UpdatedAt" FROM import_users CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
INSERT INTO entity(id,entity_type,parent_id,created_by,created_at,updated_at)
 SELECT "AccountID",'account',"ID",m.entity_id,"AccountCreatedAt","AccountUpdatedAt" FROM import_users CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
INSERT INTO "user"(id,email,first_name,last_name,phone,status)
 SELECT "ID","Email","FirstName","LastName","Phone",'active' FROM import_users;
INSERT INTO account(id) SELECT "AccountID" FROM import_users;
INSERT INTO storage_bucket(entity_id,max_file_size)
 SELECT "ID",15728640 FROM import_users UNION ALL SELECT "AccountID",15728640 FROM import_users;
INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at,provider_confirmed)
 SELECT "ID",'kratos',"AuthenticationID"::text,'bound',now(),false FROM import_users WHERE "AuthenticationID" IS NOT NULL;
INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by)
 SELECT p.id,"AccountID",m.entity_id FROM import_users CROSS JOIN license_plan p CROSS JOIN entity_marker m
 WHERE p.enabled AND p.scope='account' AND p.auto_assign_to @> ARRAY['user']::authz_entity_type[] AND m.name='legacy-unrecorded-assigner';
