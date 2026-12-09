package actors

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type organization struct {
	ID, AccountID               uuid.UUID
	CreatedAt, AccountCreatedAt time.Time
	LegacyHandle                string
	LegalName, Domain, Website  string
	ContactEmail                *string
	Settings                    json.RawMessage
	VerificationState           *string
	SourceProfileID             uuid.UUID  `json:"-"`
	AccountProfileID            *uuid.UUID `json:"-"`
	UpdatedAt, AccountUpdatedAt time.Time
}

// Each legacy verification machine state is its same-named declared organization:verification
// state; no machine state is the legacy initial state notVerified. Any other value has no correspondence (NULL here,
// refused by readOrganizations).
const organizationsSQL = `SELECT o.id,o."accountID",a."createdDate",aa."createdDate",a."nameID",
 o."legalEntityName",o.domain,o.website,NULLIF(o."contactEmail",''),
 jsonb_strip_nulls(jsonb_build_object('allow_domain_join',o.settings#>'{membership,allowUsersMatchingDomainToJoin}',
 'allow_applications',o.settings#>'{membership,allowApplications}',
 'membership',CASE WHEN o.settings#>>'{membership,allowSpaceInvitations}' IS NOT NULL
   THEN jsonb_build_object('allow_space_invitations',o.settings#>'{membership,allowSpaceInvitations}') END,
 'security',NULLIF(jsonb_strip_nulls(jsonb_build_object(
   'second_factor_required',o.settings#>'{security,secondFactorRequired}',
   'second_factor_required_since',o.settings#>'{security,secondFactorRequiredSince}')),'{}'::jsonb),
 'contribution_roles_publicly_visible',o.settings#>'{privacy,contributionRolesPubliclyVisible}')),
 CASE COALESCE(l."machineState"::jsonb->>'value','notVerified') WHEN 'notVerified' THEN 'not_verified'
 WHEN 'verificationPending' THEN 'verification_pending' WHEN 'manuallyVerified' THEN 'manually_verified'
 WHEN 'rejected' THEN 'rejected' WHEN 'archived' THEN 'archived' END,
 p.id,aa."profileId",a."updatedDate",aa."updatedDate"
 FROM admitted.organization o JOIN admitted.actor a ON a.id=o.id JOIN admitted.profile p ON p.id=a."profileId"
 JOIN admitted.account ac ON ac.id=o."accountID" JOIN admitted.actor aa ON aa.id=ac.id
 LEFT JOIN admitted.organization_verification v ON v.id=o."verificationId" LEFT JOIN admitted.lifecycle l ON l.id=v."lifecycleId"
 ORDER BY o.id`

const organizationInsertSQL = `
CREATE TEMP TABLE import_organizations ON COMMIT DROP AS SELECT * FROM jsonb_to_recordset($1::jsonb->1)
 o("ID" uuid,"AccountID" uuid,"CreatedAt" timestamptz,"AccountCreatedAt" timestamptz,"LegacyHandle" text,
 "LegalName" text,"Domain" text,"Website" text,"ContactEmail" text,"Settings" jsonb,"VerificationState" text,
 "UpdatedAt" timestamptz,"AccountUpdatedAt" timestamptz);
INSERT INTO entity(id,entity_type,parent_id,handle,created_by,created_at,updated_at)
 SELECT "ID",'organization',platform_id(),"LegacyHandle",m.entity_id,"CreatedAt","UpdatedAt" FROM import_organizations CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
INSERT INTO entity(id,entity_type,parent_id,created_by,created_at,updated_at)
 SELECT "AccountID",'account',"ID",m.entity_id,"AccountCreatedAt","AccountUpdatedAt" FROM import_organizations CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
INSERT INTO organization(id,legal_name,domain,website,contact_email,verification_state,verified_by,status)
 SELECT "ID","LegalName","Domain","Website","ContactEmail","VerificationState",
 CASE WHEN "VerificationState"='manually_verified' THEN m.entity_id END,'active' FROM import_organizations CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-verifier';
INSERT INTO account(id) SELECT "AccountID" FROM import_organizations;
INSERT INTO storage_bucket(entity_id,max_file_size) SELECT "ID",15728640 FROM import_organizations UNION ALL SELECT "AccountID",15728640 FROM import_organizations;
INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by)
 SELECT p.id,"AccountID",m.entity_id FROM import_organizations CROSS JOIN license_plan p CROSS JOIN entity_marker m
 WHERE p.enabled AND p.scope='account' AND p.auto_assign_to @> ARRAY['organization']::authz_entity_type[] AND m.name='legacy-unrecorded-assigner';
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT "ID",t.id,"Settings",m.entity_id FROM import_organizations CROSS JOIN attribute_type t CROSS JOIN entity_marker m
 WHERE t.namespace='core' AND t.name='org_settings' AND m.name='legacy-unrecorded-updater' AND "Settings" IS NOT NULL;
-- legacy organizations have no contact preference; each gets the contact fact's default.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT "ID",'organization','contact',f.default_value FROM import_organizations
 JOIN fact_type f ON (f.entity_type,f.fact_id)=('organization','contact');`
