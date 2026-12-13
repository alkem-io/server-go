package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha3"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/secretbox"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

type importFixture struct {
	source, target            *pgxpool.Pool
	root, dir, binary, output string
	users                     []importUser
	spaces                    []uuid.UUID
	catalog                   [][]string
}

type importUser = testkit.ImportFixtureUser

type importOrganization struct {
	ID, AccountID, VerificationID uuid.UUID
}

type importPlan struct {
	ID                            uuid.UUID
	Name, Credential, Scope, Tier string
	Entitlement                   string
}

func (f *importFixture) addLicenseCatalogue(t *testing.T) []importPlan {
	t.Helper()
	plans := []importPlan{
		{Name: "SPACE_LICENSE_FREE", Credential: "space-license-free", Scope: "space", Tier: "free", Entitlement: "space-free"},
		{Name: "SPACE_LICENSE_PLUS", Credential: "space-license-plus", Scope: "space", Tier: "plus", Entitlement: "space-plus"},
		{Name: "SPACE_LICENSE_PREMIUM", Credential: "space-license-premium", Scope: "space", Tier: "premium", Entitlement: "space-premium"},
		{Name: "SPACE_LICENSE_ENTERPRISE", Credential: "space-license-enterprise", Scope: "space", Tier: "enterprise"},
		{Name: "ACCOUNT_LICENSE_PLUS", Credential: "account-license-plus", Scope: "account", Tier: "plus"},
		{Name: "SPACE_FEATURE_WHITEBOARD_MULTI_USER", Credential: "space-feature-whiteboard-multi-user", Scope: "space", Tier: "feature", Entitlement: "space-flag-whiteboard-multi-user"},
		{Name: "SPACE_FEATURE_MEMO_MULTI_USER", Credential: "space-feature-memo-multi-user", Scope: "space", Tier: "feature", Entitlement: "space-flag-memo-multi-user"},
		{Name: "SPACE_FEATURE_SAVE_AS_TEMPLATE", Credential: "space-feature-save-as-template", Scope: "space", Tier: "feature", Entitlement: "space-flag-save-as-template"},
		{Name: "SPACE_FEATURE_VIRTUAL_CONTRIBUTORS", Credential: "space-feature-virtual-contributors", Scope: "space", Tier: "feature", Entitlement: "space-flag-virtual-contributor-access"},
		{Name: "SPACE_FEATURE_OFFICE_DOCUMENTS", Credential: "space-feature-office-documents", Scope: "space", Tier: "feature", Entitlement: "space-flag-office-documents"},
		{Name: "SPACE_FEATURE_MEMO_SIGNING", Credential: "space-feature-memo-signing", Scope: "space", Tier: "feature", Entitlement: "space-flag-memo-signing"},
	}
	policy, framework := uuid.New(), uuid.New()
	var rules []map[string]any
	for i := range plans {
		p := &plans[i]
		p.ID = uuid.New()
		kind := p.Scope + "-plan"
		if p.Tier == "feature" {
			kind = p.Scope + "-feature-flag"
		}
		_, err := f.source.Exec(t.Context(), `INSERT INTO license_plan(id,version,name,enabled,"sortOrder","pricePerMonth","isFree","trialEnabled","requiresPaymentMethod","requiresContactSupport","licenseCredential",type,"assignToNewUserAccounts","assignToNewOrganizationAccounts")
 VALUES($1,1,$2,$3,$4,12345678.91,$5,$6,$7,$8,$9,$10,$11,$12)`, p.ID, p.Name, i%3 != 0, i*7+10, i%2 == 0, i%3 == 0, i%4 == 0, i%5 == 0, p.Credential, kind, i%2 == 0, i%3 == 0)
		require.NoError(t, err)
		var grants []map[string]any
		if p.Entitlement != "" {
			grants = append(grants, map[string]any{"type": p.Entitlement, "limit": 99 + i})
		}
		if p.Scope == "account" {
			for j, entitlement := range []string{"account-space-free", "account-space-plus", "account-space-premium", "account-virtual-contributor", "account-innovation-pack", "account-innovation-hub", "account-ai-assistant-tokens-month"} {
				grants = append(grants, map[string]any{"type": entitlement, "limit": 30 + j})
			}
		}
		if len(grants) > 0 {
			rules = append(rules, map[string]any{"credentialType": p.Credential, "grantedEntitlements": grants})
		}
	}
	raw, err := json.Marshal(rules)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO license_policy(id,version,"credentialRules") VALUES($1,1,$2)`, policy, string(raw))
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO licensing_framework(id,version,"licensePolicyId") VALUES($1,1,$2)`, framework, policy)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE platform SET "licensingFrameworkId"=$1`, framework)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO license_plan(id,version,name,"sortOrder","licenseCredential",type) VALUES($1,1,'SPACE_FEATURE_VIRTUAL_CONTIBUTORS',70,'space-feature-virtual-contributors','space-feature-flag')`, uuid.New())
	require.NoError(t, err)
	return plans
}

func TestImporterAccountsLicensingPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Plus billing holder", "Base billing holder", "Zero baseline holder")
	plans := f.addLicenseCatalogue(t)
	var removed uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT id FROM license_plan WHERE name='SPACE_FEATURE_VIRTUAL_CONTIBUTORS'`).Scan(&removed))
	baseline := `{"spaceFree":2,"spacePlus":0,"spacePremium":4,"virtualContributor":5,"innovationPacks":0,"startingPages":7}`
	for _, u := range f.users[:2] {
		_, err := f.source.Exec(t.Context(), `UPDATE account SET "baselineLicensePlan"=$2 WHERE id=$1`, u.AccountID, baseline)
		require.NoError(t, err)
	}
	_, err := f.source.Exec(t.Context(), `UPDATE account SET "externalSubscriptionID"=$2 WHERE id=$1`, f.users[0].AccountID, "fixture-plus-billing")
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE account SET "externalSubscriptionID"=$2 WHERE id=$1`, f.users[1].AccountID, "fixture-base-billing")
	require.NoError(t, err)
	held := make([]uuid.UUID, len(plans))
	holders := map[string]uuid.UUID{"space": f.spaces[0], "account": f.users[0].AccountID}
	for i, p := range plans {
		held[i] = uuid.New()
		holder := holders[p.Scope]
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"actorId","resourceID","createdDate",expires)
 VALUES($1,1,$2,$3,$3::uuid::text,'2010-02-03T04:05:06Z',CASE WHEN $4 THEN '2020-03-04T05:06:07'::timestamp ELSE '2040-03-04T05:06:07'::timestamp END)`, held[i], p.Credential, holder, i%2 == 0)
		require.NoError(t, err)
	}
	keeper, tied := uuid.UUID{15: 32}, uuid.UUID{15: 48}
	for _, id := range []uuid.UUID{tied, keeper} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"actorId","resourceID","createdDate",expires)
 VALUES($1,1,'space-license-free',$2,$2::uuid::text,'2000-01-02T03:04:05Z','2020-03-04T05:06:07')`, id, f.spaces[0])
		require.NoError(t, err)
	}
	actorless, accountHeld, nonroot, unloaded := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	vc, persona, kb := uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO actor(id,version,type,"nameID") VALUES($1,1,'virtual-contributor','unloaded-plan-holder')`, vc)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO ai_persona(id,version,engine,prompt) VALUES($1,1,'generic-openai','[]')`, persona)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO knowledge_base(id,version) VALUES($1,1)`, kb)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO virtual_contributor(id,"rowId",settings,"platformSettings","aiPersonaID","listedInStore","searchVisibility","dataAccessMode","interactionModes","bodyOfKnowledgeType","accountId","knowledgeBaseId")
 VALUES($1,1,'{}','{}',$2,false,'account','read','[]','none',$3,$4)`, vc, persona, f.users[0].AccountID, kb)
	require.NoError(t, err)
	for _, row := range []struct {
		id     uuid.UUID
		holder *uuid.UUID
	}{{actorless, nil}, {accountHeld, &f.users[1].AccountID}, {nonroot, &f.spaces[1]}, {unloaded, &vc}} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"actorId","resourceID") VALUES($1,1,'space-feature-virtual-contributors',$2,$3::uuid::text)`, row.id, row.holder, f.spaces[0])
		require.NoError(t, err)
	}
	var before, after string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(c)::text,',' ORDER BY id)) FROM credential c`).Scan(&before))
	f.bindDSNs(t)
	command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private synthetic fixtures.
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Contains(t, string(output), "import complete")
	require.NoError(t, migrations.Check(t.Context(), f.target))
	holders["space"] = f.importedSpaceID(t, holders["space"])
	for i, p := range plans {
		t.Run(p.Name, func(t *testing.T) {
			var name, scope, tier, price string
			var rank int
			var enabled, contact, free, trial, payment bool
			var auto []string
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT name,scope::text,tier,sort_order,enabled,requires_contact,
 auto_assign_to::text[],pricing->>'price_per_month',(pricing->>'is_free')::boolean,(pricing->>'trial_enabled')::boolean,(pricing->>'requires_payment_method')::boolean FROM license_plan WHERE id=$1`, p.ID).Scan(&name, &scope, &tier, &rank, &enabled, &contact, &auto, &price, &free, &trial, &payment))
			require.Equal(t, p.Name, name)
			require.Equal(t, p.Scope, scope)
			require.Equal(t, p.Tier, tier)
			require.Equal(t, i*7+10, rank)
			require.Equal(t, i%3 != 0, enabled)
			require.Equal(t, i%5 == 0, contact)
			require.Equal(t, i%2 == 0, free)
			require.Equal(t, i%3 == 0, trial)
			require.Equal(t, i%4 == 0, payment)
			require.Equal(t, "12345678.91", price)
			expectedAuto := []string{}
			if i%2 == 0 {
				expectedAuto = append(expectedAuto, "user")
			}
			if i%3 == 0 {
				expectedAuto = append(expectedAuto, "organization")
			}
			require.Equal(t, expectedAuto, auto)
			var entitlements map[string]*int
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT COALESCE(jsonb_object_agg(entitlement,quantity),'{}') FROM plan_entitlement WHERE plan_id=$1`, p.ID).Scan(&entitlements))
			switch {
			case p.Scope == "account":
				for j, key := range []string{"account-space-free", "account-space-plus", "account-space-premium", "account-virtual-contributor", "account-innovation-pack", "account-innovation-hub", "account-ai-assistant-tokens-month"} {
					require.NotNil(t, entitlements[key])
					require.Equal(t, 30+j, *entitlements[key])
				}
				require.Len(t, entitlements, 7)
			case p.Entitlement == "":
				require.Empty(t, entitlements)
			default:
				require.Equal(t, map[string]*int{p.Entitlement: nil}, entitlements)
			}
			id := held[i]
			if i == 0 {
				id = keeper
			}
			var sourcePlan, target, assigner uuid.UUID
			var assigned, expiry time.Time
			var recordedExpiry, recordedAssigned time.Time
			require.NoError(t, f.source.QueryRow(t.Context(), `SELECT "createdDate",expires AT TIME ZONE 'UTC' FROM credential WHERE id=$1`, id).Scan(&recordedAssigned, &recordedExpiry))
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT plan_id,target_entity_id,assigned_by,assigned_at,expires_at FROM plan_assignment WHERE id=$1`, id).Scan(&sourcePlan, &target, &assigner, &assigned, &expiry))
			require.Equal(t, p.ID, sourcePlan)
			require.Equal(t, holders[p.Scope], target)
			require.True(t, recordedAssigned.Equal(assigned))
			require.True(t, recordedExpiry.Equal(expiry))
			var unrecorded uuid.UUID
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-assigner'`).Scan(&unrecorded))
			require.Equal(t, unrecorded, assigner)
		})
	}
	baselineIDs := make([]uuid.UUID, 0, 2)
	for _, u := range f.users[:2] {
		var planID, assignmentID uuid.UUID
		var name string
		var quantities map[string]int
		var emptyMetadata, constructionTime bool
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT p.id,a.id,p.name,p.enabled AND p.scope='account' AND p.tier IS NULL AND p.pricing IS NULL AND cardinality(p.auto_assign_to)=0 AND a.expires_at IS NULL AND a.external_ref IS NULL,
 a.assigned_at=(SELECT b.assigned_at FROM plan_assignment b JOIN license_plan bp ON bp.id=b.plan_id WHERE b.target_entity_id=a.target_entity_id AND bp.name='Base account'),
 (SELECT jsonb_object_agg(entitlement,quantity) FROM plan_entitlement WHERE plan_id=p.id)
 FROM plan_assignment a JOIN license_plan p ON p.id=a.plan_id WHERE a.target_entity_id=$1 AND p.name LIKE 'Imported account baseline %'`, u.AccountID).Scan(&planID, &assignmentID, &name, &emptyMetadata, &constructionTime, &quantities))
		require.Equal(t, uuid.Version(7), planID.Version())
		require.Equal(t, uuid.Version(7), assignmentID.Version())
		require.Equal(t, "Imported account baseline "+planID.String(), name)
		require.True(t, emptyMetadata)
		require.True(t, constructionTime)
		require.Equal(t, map[string]int{"account-space-free": 2, "account-space-plus": 0, "account-space-premium": 4, "account-virtual-contributor": 5, "account-innovation-pack": 0, "account-innovation-hub": 7}, quantities)
		baselineIDs = append(baselineIDs, planID)
	}
	require.NotEqual(t, baselineIDs[0], baselineIDs[1])
	var refs map[string]string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_object_agg(p.name,a.external_ref) FROM plan_assignment a JOIN license_plan p ON p.id=a.plan_id WHERE a.external_ref IS NOT NULL`).Scan(&refs))
	require.Equal(t, map[string]string{"ACCOUNT_LICENSE_PLUS": "fixture-plus-billing", "Base account": "fixture-base-billing"}, refs)
	var baselineCount, nativeBase, allPlans, allAssignments, disabled int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM license_plan WHERE name LIKE 'Imported account baseline %'),
 (SELECT count(*) FROM plan_assignment a JOIN license_plan p ON p.id=a.plan_id WHERE p.name='Base account'),
 (SELECT count(*) FROM license_plan),(SELECT count(*) FROM plan_assignment),
 (SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O')`).Scan(&baselineCount, &nativeBase, &allPlans, &allAssignments, &disabled))
	require.Equal(t, 2, baselineCount)
	require.Equal(t, len(f.users), nativeBase)
	require.Equal(t, len(plans)+1+baselineCount, allPlans)
	require.Equal(t, len(plans)+len(f.users)+baselineCount, allAssignments, "source auto-assignment metadata must not replay grants")
	require.Zero(t, disabled)
	_, err = f.target.Exec(t.Context(), `INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)`, plans[0].ID, f.users[0].ID)
	require.ErrorContains(t, err, "plan scope does not match assignment target")
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(c)::text,',' ORDER BY id)) FROM credential c`).Scan(&after))
	require.Equal(t, before, after)
	var report struct {
		Counts      actors.Report
		WallSeconds float64
	}
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Positive(t, report.WallSeconds)
	require.Equal(t, actors.Count{Read: 12, Written: 11, Skipped: 1, SkippedIDs: []uuid.UUID{removed}}, report.Counts["license_plan/preparation"])
	require.Equal(t, actors.Count{Read: 11, Written: 11}, report.Counts["license_plan"])
	require.Equal(t, actors.Count{Read: 16, Written: 16}, report.Counts["plan_entitlement"])
	require.EqualValues(t, 17, report.Counts["plan_assignment"].Read)
	require.EqualValues(t, 11, report.Counts["plan_assignment"].Written)
	require.EqualValues(t, 4, report.Counts["plan_assignment"].Skipped)
	require.ElementsMatch(t, []uuid.UUID{held[0], tied}, report.Counts["plan_assignment"].AlteredIDs)
	for reason, id := range map[string]uuid.UUID{"actorless": actorless, "account_held_space": accountHeld, "nonroot_space": nonroot, "unloaded_endpoint": unloaded} {
		require.Equal(t, actors.Count{Skipped: 1, SkippedIDs: []uuid.UUID{id}}, report.Counts["plan_assignment/"+reason])
	}
	require.EqualValues(t, 2, report.Counts["account/baseline"].Written)
	require.EqualValues(t, 2, report.Counts["account/billing"].Written)
	lapsed := []uuid.UUID{keeper}
	for i := 2; i < len(held); i += 2 {
		lapsed = append(lapsed, held[i])
	}
	require.ElementsMatch(t, lapsed, report.Counts["plan_assignment/lapsed"].AlteredIDs)
	require.EqualValues(t, len(lapsed), report.Counts["plan_assignment/lapsed"].Written)
}

func TestImporterLicenseMappingRefusals(t *testing.T) {
	for _, failure := range []string{"unknown-plan", "multiple-plans", "fractional-quantity", "missing-quantity"} {
		t.Run(failure, func(t *testing.T) {
			f := newImportFixture(t, "Refused licence source")
			plans := f.addLicenseCatalogue(t)
			var err error
			var refusal string
			switch failure {
			case "unknown-plan":
				_, err = f.source.Exec(t.Context(), `UPDATE license_plan SET "licenseCredential"='space-license-unknown' WHERE id=$1`, plans[0].ID)
				refusal = "credential_type"
			case "multiple-plans":
				_, err = f.source.Exec(t.Context(), `UPDATE license_plan SET "licenseCredential"=$2 WHERE id=$1`, plans[1].ID, plans[0].Credential)
				refusal = "import_plans_credential_type_key"
			case "fractional-quantity":
				_, err = f.source.Exec(t.Context(), `UPDATE license_policy SET "credentialRules"='[{"credentialType":"account-license-plus","grantedEntitlements":[{"type":"account-space-plus","limit":1.5}]}]'`)
				refusal = "invalid input syntax for type integer"
			case "missing-quantity":
				_, err = f.source.Exec(t.Context(), `UPDATE license_policy SET "credentialRules"='[{"credentialType":"account-license-plus","grantedEntitlements":[{"type":"account-space-plus"}]}]'`)
				refusal = "import_account_quantity_required"
			}
			require.NoError(t, err)
			f.bindDSNs(t)
			command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private synthetic fixtures.
			output, err := command.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(output), refusal)
			var complete bool
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM entity WHERE id=$1)
 AND NOT EXISTS(SELECT FROM license_plan WHERE id=$2) AND NOT EXISTS(SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O')`, f.users[0].ID, plans[0].ID).Scan(&complete))
			require.True(t, complete)
			_, err = os.Stat(f.output)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

type importRequest struct {
	ID, RoleSet, Resource uuid.UUID
	Kind                  string
	Actor, Creator        *uuid.UUID
	Email, State          *string
	Profile, Ancestors    *bool
	Message, Language     *string
	Roles                 []string
	Extra                 string
	Answers               any
	Created, Updated      time.Time
	Initial               bool
}

func (f *importFixture) addMembershipHistory(t *testing.T) []importRequest {
	t.Helper()
	f.addLicenseCatalogue(t)
	org := f.addOrganization(t, "Request organization", "request-organization", `{}`, `{"value":"notVerified"}`)
	var spaceRoles, platform uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT c."roleSetId" FROM space s JOIN community c ON c.id=s."communityId" WHERE s.id=$1`, f.spaces[0]).Scan(&spaceRoles))
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT id FROM platform`).Scan(&platform))
	orgRoles, platformRoles, form := uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO role_set(id,version,"entryRoleName",type) VALUES($1,1,'associate','organization'),($2,1,'global-registered','platform')`, orgRoles, platformRoles)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE organization SET "roleSetId"=$2 WHERE id=$1`, org.ID, orgRoles)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE platform SET "roleSetId"=$2 WHERE id=$1`, platform, platformRoles)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO role(id,version,name,credential,"parentCredentials","requiresEntryRole","requiresSameRoleInParentRoleSet","userPolicy","organizationPolicy","virtualContributorPolicy","roleSetId")
 SELECT uuid_generate_v4(),1,name,jsonb_build_object('type',CASE WHEN name='admin' THEN 'space-admin' ELSE 'organization-'||name END,'resourceID',$2::uuid::text),'[]',false,false,'{}','{}','{}',$1
 FROM unnest(ARRAY['associate','admin','owner']) name`, orgRoles, org.ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO role(id,version,name,credential,"parentCredentials","requiresEntryRole","requiresSameRoleInParentRoleSet","userPolicy","organizationPolicy","virtualContributorPolicy","roleSetId")
 SELECT uuid_generate_v4(),1,name,jsonb_build_object('type',name,'resourceID',''),'[]',false,false,'{}','{}','{}',$1
 FROM unnest(ARRAY['feature-beta-tester','platform-support']) name`, platformRoles)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO form(id,version,description,questions) VALUES($1,1,'Current empty form','[]')`, form)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE role_set SET "applicationFormId"=$2 WHERE id=$1`, spaceRoles, form)
	require.NoError(t, err)
	approving, fresh, accepting, accepted, invited := "approving", "new", "accepting", "accepted", "invited"
	yes, no, message, language, email := true, false, "Original **welcome**\n日本語", "nl", "fixture0@example.test"
	missingCreator := uuid.New()
	rows := make([]importRequest, 0, 12)
	rows = append(rows,
		importRequest{Kind: "membership_application", RoleSet: spaceRoles, Resource: f.spaces[0], Actor: &f.users[0].ID, State: &approving, Roles: []string{"member"}, Answers: []map[string]any{{"question": "Repeated", "value": "First\nexact", "sort_order": -2}, {"question": "Other", "value": "日本語", "sort_order": 3}, {"question": "Repeated", "value": "Last exact", "sort_order": 17}}},
		importRequest{Kind: "membership_application", RoleSet: orgRoles, Resource: org.ID, Actor: &f.users[1].ID, State: &fresh, Initial: true, Roles: []string{"associate"}, Answers: []any{}},
		importRequest{Kind: "membership_invitation", RoleSet: orgRoles, Resource: org.ID, Actor: &f.users[0].ID, Creator: &f.users[1].ID, State: &accepting, Ancestors: &yes, Message: &message, Language: &language, Extra: "admin,owner", Roles: []string{"associate", "admin", "owner"}},
		importRequest{Kind: "membership_invitation", RoleSet: spaceRoles, Resource: f.spaces[0], Actor: &org.ID, State: &accepted, Ancestors: &no, Extra: "admin,lead", Roles: []string{"member", "admin", "lead"}},
		importRequest{Kind: "membership_invitation", RoleSet: spaceRoles, Resource: f.spaces[0], Actor: &f.users[1].ID, Creator: &f.users[1].ID, State: &invited, Initial: true, Ancestors: &no, Roles: []string{"member"}},
	)
	for i := range 5 {
		extra := "vc-campaign"
		if i == 4 {
			extra = "beta-tester"
		}
		claimed := i%2 == 0
		rows = append(rows, importRequest{Kind: "platform_invitation", RoleSet: platformRoles, Resource: platform, Creator: &f.users[1].ID, Email: &email, Profile: &claimed, Ancestors: &no, Extra: extra, Roles: []string{}, Message: &message, Language: &language})
	}
	rows = append(rows, importRequest{Kind: "platform_invitation", RoleSet: platformRoles, Resource: platform, Creator: &f.users[1].ID, Email: &email, Profile: &yes, Ancestors: &no, Extra: "feature-beta-tester,platform-support", Roles: []string{"feature-beta-tester", "support"}},
		importRequest{Kind: "platform_invitation", RoleSet: spaceRoles, Resource: f.spaces[0], Creator: &missingCreator, Email: &email, Profile: &yes, Ancestors: &yes, Extra: "lead", Roles: []string{"member", "lead"}})
	for i := range rows {
		r := &rows[i]
		if r.Kind == "platform_invitation" { // legacy keeps one invitation per address and role set
			address := fmt.Sprintf("fixture%d@example.test", i)
			r.Email = &address
		}
		r.ID = uuid.New()
		r.Created = time.Date(2011, 2, 3, 4, 5, 6+i, 123456000, time.FixedZone("source", 5*3600+45*60))
		r.Updated = r.Created.Add(36*time.Hour + 987*time.Microsecond)
		lifecycle := uuid.New()
		if r.State != nil {
			_, err = f.source.Exec(t.Context(), `INSERT INTO lifecycle(id,version,"machineState") VALUES($1,1,CASE WHEN $3 THEN NULL ELSE jsonb_build_object('value',$2::text)::text END)`, lifecycle, *r.State, r.Initial)
			require.NoError(t, err)
		}
		switch r.Kind {
		case "membership_application":
			_, err = f.source.Exec(t.Context(), `INSERT INTO application(id,version,"createdDate","updatedDate","userId","roleSetId","lifecycleId") VALUES($1,1,$2,$3,$4,$5,$6)`, r.ID, r.Created, r.Updated, r.Actor, r.RoleSet, lifecycle)
		case "membership_invitation":
			_, err = f.source.Exec(t.Context(), `INSERT INTO invitation(id,version,"createdDate","updatedDate","invitedActorId","roleSetId","lifecycleId","createdBy","welcomeMessage","suggestedLanguage","invitedToParent","extraRoles") VALUES($1,1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, r.ID, r.Created, r.Updated, r.Actor, r.RoleSet, lifecycle, r.Creator, r.Message, r.Language, r.Ancestors, r.Extra)
		case "platform_invitation":
			_, err = f.source.Exec(t.Context(), `INSERT INTO platform_invitation(id,version,"createdDate","updatedDate","roleSetId","createdBy",email,"profileCreated","roleSetInvitedToParent","roleSetExtraRoles","welcomeMessage","suggestedLanguage","firstName","lastName") VALUES($1,1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'',NULL)`, r.ID, r.Created, r.Updated, r.RoleSet, r.Creator, r.Email, r.Profile, r.Ancestors, r.Extra, r.Message, r.Language)
		}
		require.NoError(t, err)
	}
	for _, answer := range []struct {
		question, value string
		order           int
	}{{"Repeated", "Last exact", 17}, {"Repeated", "First\nexact", -2}, {"Other", "日本語", 3}} {
		id := uuid.New()
		_, err = f.source.Exec(t.Context(), `INSERT INTO nvp(id,version,name,value,"sortOrder") VALUES($1,1,$2,$3,$4)`, id, answer.question, answer.value, answer.order)
		require.NoError(t, err)
		_, err = f.source.Exec(t.Context(), `INSERT INTO application_questions("applicationId","nvpId") VALUES($1,$2)`, rows[0].ID, id)
		require.NoError(t, err)
	}
	_, err = f.source.Exec(t.Context(), `INSERT INTO nvp(id,version,name,value,"sortOrder") VALUES($1,1,'Unowned question','Original orphan value',0)`, uuid.New())
	require.NoError(t, err)
	return rows
}

func TestImporterMembershipHistoryPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Addressed person", "Original inviter")
	requests := f.addMembershipHistory(t)
	f.exec(t, `INSERT INTO credential(id,version,type,"actorId","resourceID")
 VALUES(uuid_generate_v4(),1,'space-invitee',$1,$3::uuid::text),
       (uuid_generate_v4(),1,'space-invitee',$2,$3::uuid::text)`,
		requests[4].Actor, requests[3].Actor, f.spaces[0])
	const sourceBag = `SELECT jsonb_build_object('application',(SELECT md5(string_agg(to_jsonb(a)::text,',' ORDER BY id)) FROM application a),
 'invitation',(SELECT md5(string_agg(to_jsonb(a)::text,',' ORDER BY id)) FROM invitation a),
 'platform_invitation',(SELECT md5(string_agg(to_jsonb(a)::text,',' ORDER BY id)) FROM platform_invitation a),
 'nvp',(SELECT md5(string_agg(to_jsonb(a)::text,',' ORDER BY id)) FROM nvp a),
 'lifecycle',(SELECT md5(string_agg(to_jsonb(a)::text,',' ORDER BY id)) FROM lifecycle a),
 'credential',(SELECT md5(string_agg(to_jsonb(a)::text,',' ORDER BY id)) FROM credential a))`
	var before, after map[string]any
	require.NoError(t, f.source.QueryRow(t.Context(), sourceBag).Scan(&before))
	f.bindDSNs(t)
	command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private synthetic fixtures.
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	var unrecorded, decider, platform, sourcePlatform uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT creator.entity_id,decider.entity_id,platform_id()
 FROM entity_marker creator,entity_marker decider
 WHERE creator.name='legacy-unrecorded-creator' AND decider.name='legacy-unrecorded-decider'`).Scan(&unrecorded, &decider, &platform))
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT id FROM platform WHERE "roleSetId"=$1`, requests[5].RoleSet).Scan(&sourcePlatform))
	space := f.importedSpaceID(t, f.spaces[0])
	for _, r := range requests {
		var actual map[string]json.RawMessage
		var created, updated time.Time
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT to_jsonb(e)||to_jsonb(r),e.created_at,e.updated_at FROM entity e JOIN membership_request r USING(id) WHERE r.id=$1`, r.ID).Scan(&actual, &created, &updated))
		require.True(t, r.Created.Equal(created))
		require.True(t, r.Updated.Equal(updated))
		require.False(t, created.Equal(updated))
		delete(actual, "created_at")
		delete(actual, "updated_at")
		creator, resource := unrecorded, r.Resource
		if r.Creator != nil {
			creator = *r.Creator
		}
		switch r.Resource {
		case sourcePlatform:
			resource = platform
		case f.spaces[0]:
			resource = space
		}
		var machine any
		switch r.Kind {
		case "membership_application":
			machine = "membership_request:application"
		case "membership_invitation":
			machine = "membership_request:invitation"
		case "platform_invitation":
			machine = "membership_request:platform_invitation"
			r.State = new("invited")
			if *r.Profile {
				r.State = new("archived")
			}
		}
		var decidedBy *uuid.UUID
		if r.Kind == "membership_invitation" && r.State != nil && *r.State == "accepted" {
			decidedBy = &decider
		}
		// Parented on the resource, updated_at on the entity, no resource_id/invitee.
		expected := map[string]any{"id": r.ID, "entity_type": "membership_request", "parent_id": resource, "handle": nil, "authoring_scope_id": nil, "created_by": creator,
			"parent_request_id": nil, "kind": r.Kind, "actor_id": r.Actor, "email": r.Email, "state": r.State, "machine": machine, "profile_created": r.Profile, "invited_to_parent": r.Ancestors,
			"roles": r.Roles, "withheld_roles": []any{}, "token_hash": nil, "use_limit": nil, "message": r.Message, "answers": r.Answers, "language": r.Language, "decided_by": decidedBy, "decided_at": nil, "expires_at": nil}
		want, err := json.Marshal(expected)
		require.NoError(t, err)
		got, err := json.Marshal(actual)
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(got))
		var addressee *uuid.UUID
		var lifecycle *string
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT target_entity_id FROM entity_reference WHERE owner_entity_id=$1 AND role='addressee'),
 (SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND entity_type='membership_request' AND fact_id='lifecycle_state')`, r.ID).Scan(&addressee, &lifecycle))
		require.Equal(t, r.Actor, addressee)
		require.Equal(t, r.State, lifecycle)
	}
	var grantedVia uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT granted_via FROM credential
 WHERE resource_id=$1 AND actor_id=$2 AND role::text='invitee'`, space, requests[4].Actor).Scan(&grantedVia))
	require.Equal(t, requests[4].ID, grantedVia)
	var stale int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential
 WHERE resource_id=$1 AND actor_id=$2 AND role::text='invitee'`, space, requests[3].Actor).Scan(&stale))
	require.Zero(t, stale)
	var parked, noReplay bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM parked_actor WHERE id=$1),NOT EXISTS(SELECT FROM credential WHERE actor_id=ANY($2::uuid[]) AND role::text IN ('member','lead','associate','admin','owner','support','feature-beta-tester') AND resource_id=ANY($3::uuid[]))`, requests[len(requests)-1].Creator, []uuid.UUID{f.users[0].ID, f.users[1].ID, *requests[3].Actor}, []uuid.UUID{space, requests[1].Resource, platform}).Scan(&parked, &noReplay))
	require.True(t, parked)
	require.True(t, noReplay)
	var count, disabled int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM membership_request),(SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O')`).Scan(&count, &disabled))
	require.Equal(t, len(requests), count)
	require.Zero(t, disabled)
	_, err = f.target.Exec(t.Context(), `UPDATE entity SET handle='invalid-parentless-request' WHERE id=$1`, requests[0].ID)
	require.Error(t, err)
	require.NoError(t, f.source.QueryRow(t.Context(), sourceBag).Scan(&after))
	require.Equal(t, before, after)
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	for kind, expected := range map[string]int64{"membership_application": 2, "membership_invitation": 3, "platform_invitation": 7} {
		require.Equal(t, expected, report.Counts[kind].Read)
		require.Equal(t, expected, report.Counts[kind].Written)
		require.Zero(t, report.Counts[kind].Skipped)
		require.Empty(t, report.Counts[kind].SkippedIDs)
	}
	require.Equal(t, actors.Count{Read: 2, Written: 2}, report.Counts["platform_invitation/invited"])
	require.Equal(t, actors.Count{Read: 5, Written: 5}, report.Counts["platform_invitation/archived"])
	require.EqualValues(t, 4, report.Counts["nvp"].Read)
	require.EqualValues(t, 3, report.Counts["nvp"].Written)
	require.EqualValues(t, 1, report.Counts["nvp"].Skipped)
	require.Len(t, report.Counts["nvp"].SkippedIDs, 1)
	require.EqualValues(t, 6, report.Counts["membership_request/implicit_entry_value"].Skipped)
	require.EqualValues(t, 5, report.Counts["membership_request/retired_extra_value"].Skipped)
	require.ElementsMatch(t, []uuid.UUID{requests[5].ID, requests[6].ID, requests[7].ID, requests[8].ID, requests[9].ID}, report.Counts["membership_request/retired_extra_value"].SkippedIDs)
	require.EqualValues(t, 7, report.Counts["platform_invitation/dropped_name_value"].Skipped)
	require.EqualValues(t, 3, report.Counts["membership_request/unrecorded_creator"].Written)
	require.EqualValues(t, 2, report.Counts["membership_request/restored_initial"].Written)
	require.ElementsMatch(t, []uuid.UUID{requests[1].ID, requests[4].ID}, report.Counts["membership_request/restored_initial"].AlteredIDs)
	require.Equal(t, actors.Count{Written: 1, AlteredIDs: []uuid.UUID{requests[len(requests)-1].ID}}, report.Counts["membership_request/parked_creator"])
}

func TestImporterMembershipMappingRefusals(t *testing.T) {
	for _, failure := range []string{"malformed-resource", "wrong-resource", "unknown-role", "unknown-state", "missing-lifecycle"} {
		t.Run(failure, func(t *testing.T) {
			f := newImportFixture(t, "Refused addressed person", "Original inviter")
			requests := f.addMembershipHistory(t)
			var err error
			switch failure {
			case "malformed-resource":
				_, err = f.source.Exec(t.Context(), `UPDATE role SET credential=jsonb_set(credential,'{resourceID}','"malformed"') WHERE "roleSetId"=$1 AND name='admin'`, requests[1].RoleSet)
			case "wrong-resource":
				_, err = f.source.Exec(t.Context(), `UPDATE role SET credential=jsonb_set(credential,'{resourceID}',to_jsonb($2::uuid::text)) WHERE "roleSetId"=$1 AND name='admin'`, requests[1].RoleSet, f.spaces[0])
			case "unknown-role":
				_, err = f.source.Exec(t.Context(), `UPDATE platform_invitation SET "roleSetExtraRoles"='unknown-concrete-role' WHERE id=$1`, requests[5].ID)
			case "unknown-state":
				_, err = f.source.Exec(t.Context(), `UPDATE lifecycle SET "machineState"='{"value":"unknown-state"}' WHERE id=(SELECT "lifecycleId" FROM application WHERE id=$1)`, requests[0].ID)
			case "missing-lifecycle":
				_, err = f.source.Exec(t.Context(), `UPDATE application SET "lifecycleId"=NULL WHERE id=$1`, requests[0].ID)
			}
			require.NoError(t, err)
			f.bindDSNs(t)
			output, err := f.run(t)
			require.Error(t, err, string(output))
			require.NotContains(t, string(output), "import complete")
			var empty bool
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM membership_request) AND NOT EXISTS(SELECT FROM entity WHERE id=$1) AND NOT EXISTS(SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O')`, f.users[0].ID).Scan(&empty))
			require.True(t, empty)
			_, err = os.Stat(f.output)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestImporterApplicationFormsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Form applicant")
	org := f.addOrganization(t, "Form organization", "form-organization", `{}`, `{"value":"notVerified"}`)
	var spaceRoleSet uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT c."roleSetId" FROM space s JOIN community c ON c.id=s."communityId" WHERE s.id=$1`, f.spaces[0]).Scan(&spaceRoleSet))
	orgRoleSet, platformRoleSet := uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO role_set(id,version,"entryRoleName",type) VALUES($1,1,'associate','organization'),($2,1,'member','platform')`, orgRoleSet, platformRoleSet)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE organization SET "roleSetId"=$2 WHERE id=$1`, org.ID, orgRoleSet)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE platform SET "roleSetId"=$1`, platformRoleSet)
	require.NoError(t, err)
	spaceForm, orgForm, platformForm, orphanForm := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	questions := `[{"question":"First stored question","explanation":"Exact 日本語","required":true,"maxLength":512,"sortOrder":17},{"question":"Second stored question","explanation":"","required":false,"maxLength":0,"sortOrder":-3.5}]`
	for _, row := range []struct {
		id          uuid.UUID
		roleSet     *uuid.UUID
		description string
	}{{spaceForm, &spaceRoleSet, "Original **space** description\nSecond line"}, {orgForm, &orgRoleSet, ""}, {platformForm, &platformRoleSet, "Platform form"}, {orphanForm, nil, "No source owner"}} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO form(id,version,description,questions) VALUES($1,1,$2,$3)`, row.id, row.description, questions)
		require.NoError(t, err)
		if row.roleSet != nil {
			_, err = f.source.Exec(t.Context(), `UPDATE role_set SET "applicationFormId"=$2 WHERE id=$1`, row.roleSet, row.id)
			require.NoError(t, err)
		}
	}
	var before, after string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(f)::text,',' ORDER BY id)) FROM form f`).Scan(&before))
	f.bindDSNs(t)
	command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer with private synthetic fixtures.
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	var values map[uuid.UUID]json.RawMessage
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_object_agg(a.entity_id,a.value) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id WHERE t.namespace='core' AND t.name='application_form'`).Scan(&values))
	require.Len(t, values, 3)
	var platform uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT platform_id()`).Scan(&platform))
	for owner, description := range map[uuid.UUID]string{f.importedSpaceID(t, f.spaces[0]): "Original **space** description\nSecond line", org.ID: "", platform: "Platform form"} {
		expected := map[string]any{"description": description, "questions": []map[string]any{
			{"question": "First stored question", "explanation": "Exact 日本語", "required": true, "max_length": 512, "sort_order": 17},
			{"question": "Second stored question", "explanation": "", "required": false, "max_length": 0, "sort_order": -3.5},
		}}
		raw, err := json.Marshal(expected)
		require.NoError(t, err)
		require.JSONEq(t, string(raw), string(values[owner]))
	}
	_, err = f.target.Exec(t.Context(), `UPDATE entity_attribute a SET value=a.value FROM attribute_type t WHERE t.id=a.attribute_type_id AND t.namespace='core' AND t.name='application_form' AND a.entity_id=$1`, org.ID)
	require.NoError(t, err)
	_, err = f.target.Exec(t.Context(), `UPDATE entity_attribute a SET entity_id=$2 FROM attribute_type t WHERE t.id=a.attribute_type_id AND t.namespace='core' AND t.name='application_form' AND a.entity_id=$1`, org.ID, f.users[0].ID)
	require.ErrorContains(t, err, "attribute not allowed on entity kind")
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(f)::text,',' ORDER BY id)) FROM form f`).Scan(&after))
	require.Equal(t, before, after)
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 4, report.Counts["form"].Read)
	require.EqualValues(t, 3, report.Counts["form"].Written)
	require.EqualValues(t, 1, report.Counts["form"].Skipped)
	require.ElementsMatch(t, []uuid.UUID{orphanForm}, report.Counts["form"].SkippedIDs)
	require.NotContains(t, report.Counts, "form/unused_platform") // Q4: the platform form is imported
	require.Equal(t, actors.Count{Skipped: 1, SkippedIDs: []uuid.UUID{orphanForm}}, report.Counts["form/source_orphan"])
}

func (f *importFixture) preparationSnapshot(t *testing.T) [4]string {
	t.Helper()
	var snapshot [4]string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT
 (SELECT md5(string_agg(to_jsonb(s)::text,E'\n' ORDER BY id)) FROM space s),
 (SELECT md5(string_agg(to_jsonb(r)::text,E'\n' ORDER BY id)) FROM role r),
 (SELECT md5(string_agg(to_jsonb(c)::text,E'\n' ORDER BY id)) FROM credential c),
 (SELECT md5(string_agg(to_jsonb(s)::text,E'\n' ORDER BY id)) FROM user_settings s)`).Scan(&snapshot[0], &snapshot[1], &snapshot[2], &snapshot[3]))
	return snapshot
}

func (f *importFixture) addOrganization(t *testing.T, title, handle, settings, machine string) importOrganization {
	t.Helper()
	o := importOrganization{ID: uuid.New(), AccountID: uuid.New(), VerificationID: uuid.New()}
	profile, lifecycle := uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO profile(id,version,"displayName",tagline,description,type)
 VALUES($1,1,$2,'Exact tagline','Exact description','organization')`, profile, title)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO actor(id,version,type,"nameID","profileId","createdDate")
 VALUES($1,1,'organization',$2,$3,'2012-03-04T05:06:07Z'),($4,1,'account',$5,NULL,'2010-02-03T04:05:06Z')`, o.ID, handle, profile, o.AccountID, "account-"+handle)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO account(id,"baselineLicensePlan") VALUES($1,'{}')`, o.AccountID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO lifecycle(id,version,"machineState") VALUES($1,1,$2)`, lifecycle, machine)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO organization_verification(id,version,"organizationID",status,"lifecycleId")
 VALUES($1,1,$2::uuid::text,'verified',$3)`, o.VerificationID, o.ID, lifecycle)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO organization(id,"accountID",settings,"legalEntityName",domain,website,"contactEmail","verificationId")
 VALUES($1,$2,$3,' Exact legal name ','Duplicate.Example','https://example.test/Exact','',$4)`, o.ID, o.AccountID, settings, o.VerificationID)
	require.NoError(t, err)
	return o
}

func newImportFixture(t *testing.T, titles ...string) *importFixture {
	t.Helper()
	shared := testkit.NewPublicImportFixture(t, titles...)
	f := &importFixture{source: shared.Source, target: shared.Target, root: shared.Root,
		dir: shared.Dir, binary: shared.Binary, output: shared.Output, users: shared.Users, spaces: shared.Spaces, catalog: shared.Catalog}
	return f
}

func writeFixtureDSN(t *testing.T, path string, pool *pgxpool.Pool) {
	t.Helper()
	testkit.WriteImportFixtureDSN(t, path, pool)
}

func (f *importFixture) bindDSNs(t *testing.T) {
	t.Helper()
	writeFixtureDSN(t, filepath.Join(f.dir, "source.dsn"), f.source)
	writeFixtureDSN(t, filepath.Join(f.dir, "target.dsn"), f.target)
}

func (f *importFixture) importedSpaceID(t *testing.T, sourceID uuid.UUID) uuid.UUID {
	t.Helper()
	var targetID uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT target_id FROM import_mapping.entity_ids
 WHERE source_table='space' AND source_id=$1`, sourceID).Scan(&targetID))
	return targetID
}

func (f *importFixture) run(t *testing.T, extra ...string) ([]byte, error) {
	t.Helper()
	var output bytes.Buffer
	args := make([]string, 0, 13+len(extra))
	args = append(args, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json"))
	err := run(t.Context(), append(args, extra...), &output)
	data := output.Bytes()
	if err != nil {
		data = append(data, err.Error()...)
	}
	return data, err
}

func TestImporterHistoricalPartitionPreparationPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Historical partition owner")
	_, err := f.target.Exec(t.Context(), "ALTER DATABASE "+pgx.Identifier{f.target.Config().ConnConfig.Database}.Sanitize()+" SET TimeZone='Europe/Amsterdam'")
	require.NoError(t, err)
	f.target.Reset()
	var zone string
	require.NoError(t, f.target.QueryRow(t.Context(), "SHOW TimeZone").Scan(&zone))
	require.Equal(t, "Europe/Amsterdam", zone)
	var activityTime, inboxTime time.Time
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT
 (date_trunc('month',now())::date-interval '2 months') AT TIME ZONE 'UTC'-interval '30 minutes',
 (date_trunc('month',now())::date-interval '3 months') AT TIME ZONE 'UTC'-interval '30 minutes'`).Scan(&activityTime, &inboxTime))
	collaboration := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO collaboration(id,version) VALUES($1,1);
 UPDATE space SET "collaborationId"=$1 WHERE id=$2`, pgx.QueryExecModeSimpleProtocol, collaboration, f.spaces[0])
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO activity(id,version,"rowId","triggeredBy","resourceID","collaborationID",visibility,description,type,"createdDate")
 VALUES($1,1,1,$2,$3,$4,true,'','subspace-created',$5)`, uuid.New(), f.users[0].ID, f.spaces[1], collaboration, activityTime)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO in_app_notification(id,version,"rowId",type,state,category,"triggeredAt","receiverID",payload)
 VALUES($1,1,1,'SPACE_ADMIN_COMMUNITY_NEW_MEMBER','unread','space',$2::timestamptz AT TIME ZONE 'UTC',$3,'{}')`, uuid.New(), inboxTime, f.users[0].ID)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var actual, expected json.RawMessage
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_object_agg(c.relname,pg_get_expr(c.relpartbound,c.oid))
 FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid WHERE i.inhparent IN ('activity'::regclass,'notification'::regclass)
 AND pg_get_expr(c.relpartbound,c.oid)<>'DEFAULT'`).Scan(&actual))
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_object_agg(parent||'_'||to_char(m,'YYYY_MM'),
 format('FOR VALUES FROM (%L) TO (%L)',m,m+interval '1 month'))
 FROM (VALUES('activity',2),('notification',3)) bounds(parent,months)
 CROSS JOIN LATERAL generate_series(date_trunc('month',now())-months*interval '1 month',date_trunc('month',now())+interval '3 months',interval '1 month') m`).Scan(&expected))
	require.JSONEq(t, string(expected), string(actual))
	for _, parent := range []string{"activity", "notification"} {
		var shapes []json.RawMessage
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_agg(jsonb_build_object(
 'attributes',(SELECT jsonb_agg(jsonb_build_array(a.attname,a.atttypid::regtype::text,a.atttypmod,a.attnotnull,a.attidentity,a.attgenerated,a.attcollation,pg_get_expr(d.adbin,d.adrelid)) ORDER BY a.attnum)
  FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum WHERE a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped),
 'constraints',(SELECT jsonb_agg(pg_get_constraintdef(k.oid) ORDER BY pg_get_constraintdef(k.oid)) FROM pg_constraint k WHERE k.conrelid=c.oid),
 'indexes',(SELECT jsonb_agg(replace(pg_get_indexdef(i.indexrelid),c.relname,'partition') ORDER BY replace(pg_get_indexdef(i.indexrelid),c.relname,'partition')) FROM pg_index i WHERE i.indrelid=c.oid),
 'triggers',(SELECT jsonb_agg(jsonb_build_array(t.tgenabled,d.definition) ORDER BY d.definition)
  FROM pg_trigger t CROSS JOIN LATERAL(SELECT regexp_replace(replace(pg_get_triggerdef(t.oid),c.relname,'partition'),'RI_ConstraintTrigger_[ac]_[0-9]+','RI_ConstraintTrigger','g') AS definition) d WHERE t.tgrelid=c.oid),
 'acl',c.relacl) ORDER BY c.relname)
 FROM pg_class c WHERE c.oid IN(to_regclass($1||'_'||to_char(date_trunc('month',now())-interval '1 month','YYYY_MM')),
 to_regclass($1||'_'||to_char(now(),'YYYY_MM')))`, parent).Scan(&shapes))
		require.Len(t, shapes, 2)
		require.JSONEq(t, string(shapes[0]), string(shapes[1]), parent)
	}
}

func TestImporterConfigAndSearchPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Configuration owner")
	urls := []string{"https://frames.example.test/a", "https://frames.example.test/b", "https://other-frame.example.test/"}
	_, err := f.source.Exec(t.Context(), `UPDATE platform SET settings=jsonb_set(settings,'{integration,iframeAllowedUrls}',to_jsonb($1::text[])),"updatedDate"='2019-08-07T06:05:04Z'`, urls)
	require.NoError(t, err)
	var before, after string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT settings::text FROM platform`).Scan(&before))
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var platformUpdated time.Time
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT updated_at FROM entity WHERE id=platform_id()`).Scan(&platformUpdated))
	require.Equal(t, time.Date(2019, 8, 7, 6, 5, 4, 0, time.UTC), platformUpdated.UTC()) // the migrated root row
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT settings::text FROM platform`).Scan(&after))
	require.Equal(t, before, after)
	var settings, schema, searchSchema, categories json.RawMessage
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT a.value,t.value_schema FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=platform_id() AND t.namespace='core' AND t.name='platform_settings'`).Scan(&settings, &schema))
	var values map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(settings, &values))
	var imported []string
	require.NoError(t, json.Unmarshal(values["iframe_allowlist"], &imported))
	require.ElementsMatch(t, urls, imported)
	require.Len(t, values, 2)
	require.JSONEq(t, `[]`, string(values["notificationEmailBlacklist"]))
	var platformOwned bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_object_agg(c.value,c.settings->'type_set'),bool_and(s.owner_entity_id=platform_id())
 FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type t ON t.id=s.attribute_type_id
 WHERE t.namespace='core' AND t.name='search_categories' AND s.name='default'`).Scan(&categories, &platformOwned))
	require.True(t, platformOwned)
	require.JSONEq(t, `{"spaces":[{"entity_type":"space","kinds":["space"],"position":"any"}],
 "collaboration-tools":[{"entity_type":"post","kinds":["text","document","cta","gallery","poll","contributors","spaces","form"],"position":"callout"}],
 "framings":[{"entity_type":"document","kinds":["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"],"position":"callout"}],
 "contributions":[{"entity_type":"post","kinds":["text"],"position":"response"},{"entity_type":"document","kinds":["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"],"position":"response"}],
 "contributors":[{"entity_type":"user","kinds":[],"position":"any"},{"entity_type":"organization","kinds":[],"position":"any"}]}`, string(categories))
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT value_schema FROM attribute_type WHERE namespace='core' AND name='search_categories'`).Scan(&searchSchema))
	schemas, err := kind.CompileSchemas(map[string][]byte{"core/platform_settings": schema, "core/search_categories": searchSchema})
	require.NoError(t, err)
	require.NoError(t, schemas.Validate("core", "platform_settings", settings))
	var typeSets map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(categories, &typeSets))
	for _, types := range typeSets {
		require.NoError(t, schemas.Validate("core", "search_categories", []byte(`{"type_set":`+string(types)+`}`)))
	}
	values["iframe_allowlist"] = json.RawMessage(`["duplicate","duplicate"]`)
	invalid, err := json.Marshal(values)
	require.NoError(t, err)
	require.Error(t, schemas.Validate("core", "platform_settings", invalid))
	values["session_freshness_seconds"] = json.RawMessage(`900`)
	values["iframe_allowlist"] = json.RawMessage(`[]`)
	invalid, err = json.Marshal(values)
	require.NoError(t, err)
	require.Error(t, schemas.Validate("core", "platform_settings", invalid))
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, len(urls), report.Counts["iframe_allowlist"].Read)
	require.EqualValues(t, len(urls), report.Counts["iframe_allowlist"].Written)
	for _, value := range urls {
		require.NotContains(t, string(raw), value)
		require.NotContains(t, string(output), value)
	}
}

func TestImporterPushSubscriptionsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Imported browser owner")
	for _, status := range []string{"active", "disabled"} {
		_, err := f.source.Exec(t.Context(), `INSERT INTO push_subscription
 (id,version,"createdDate","updatedDate",endpoint,p256dh,auth,status,"userAgent","lastActiveDate","userId")
 VALUES($1,9,'2019-02-03T04:05:06','2024-03-04T05:06:07',$2,$3,$4,$5,'Fixture browser','2020-03-04T05:06:07',$6)`,
			uuid.New(), "https://push.example.test/"+status, "fixture-p256dh-"+status, "fixture-auth-"+status, status, f.users[0].ID)
		require.NoError(t, err)
	}
	f.bindDSNs(t)
	dsn, err := os.ReadFile(filepath.Join(f.dir, "target.dsn"))
	require.NoError(t, err)
	targetDSN, err := url.Parse(strings.TrimSpace(string(dsn)))
	require.NoError(t, err)
	parameters := targetDSN.Query()
	parameters.Set("timezone", "Europe/Amsterdam")
	targetDSN.RawQuery = parameters.Encode()
	directory, err := os.OpenRoot(f.dir)
	require.NoError(t, err)
	require.NoError(t, directory.WriteFile("target.dsn", []byte(targetDSN.String()), 0o600))
	require.NoError(t, directory.Close())
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var source, target json.RawMessage
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT jsonb_agg(jsonb_build_object(
 'id',id,'user_id',"userId",'endpoint',endpoint,'keys',jsonb_build_object('p256dh',p256dh,'auth',auth),
 'status',status,'user_agent',"userAgent",'last_active_at',"lastActiveDate" AT TIME ZONE 'UTC',
 'created_at',"createdDate" AT TIME ZONE 'UTC') ORDER BY id) FROM push_subscription`).Scan(&source))
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_agg(to_jsonb(s)-'transport_id' ORDER BY s.id)
 FROM push_subscription s`).Scan(&target))
	require.JSONEq(t, string(source), string(target))
	var webpush, disabled int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE t.namespace='push' AND t.name='transport.webpush'),
 count(*) FILTER (WHERE s.status='disabled') FROM push_subscription s JOIN attribute_type t ON t.id=s.transport_id`).Scan(&webpush, &disabled))
	require.Equal(t, 2, webpush)
	require.Equal(t, 1, disabled)
	data, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct {
		Counts      actors.Report
		WallSeconds float64
	}
	require.NoError(t, json.Unmarshal(data, &report))
	require.EqualValues(t, 2, report.Counts["push_subscription"].Read)
	require.EqualValues(t, 2, report.Counts["push_subscription"].Written)
	require.EqualValues(t, 2, report.Counts["source_census/push_subscription"].Read)
	require.Zero(t, report.Counts["source_census/push_subscription"].Skipped)
	require.Positive(t, report.WallSeconds)
	for _, private := range []string{"https://push.example.test/", "fixture-p256dh-", "fixture-auth-"} {
		require.NotContains(t, string(output), private)
		require.NotContains(t, string(data), private)
	}
}

func TestImporterUsersPublicCommand(t *testing.T) {
	f := newImportFixture(t, "First imported user", "Second imported user")
	_, err := f.source.Exec(t.Context(), `UPDATE credential SET issuer="actorId",expires='2030-01-02T03:04:05' WHERE type='account-admin' AND "actorId"=$1`, f.users[0].ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID") VALUES($1,1,'user-self','')`, uuid.New())
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE actor SET "updatedDate"=CASE type WHEN 'user' THEN '2021-02-03T04:05:06Z'::timestamptz ELSE '2022-03-04T05:06:07Z' END WHERE type IN ('user','account')`)
	require.NoError(t, err)
	f.bindDSNs(t)
	cmd := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- locally built binary and private synthetic fixture paths.
	data, err := cmd.CombinedOutput()
	require.NoError(t, err, string(data))
	require.NoError(t, migrations.Check(t.Context(), f.target))
	for _, u := range f.users {
		var id, account uuid.UUID
		var handle, title string
		var stamp, updated, accountUpdated time.Time
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT u.id,a.id,e.handle,p.display_name,e.created_at,e.updated_at,a.updated_at FROM "user" u JOIN entity e ON e.id=u.id JOIN profile p ON p.entity_id=u.id JOIN entity a ON a.parent_id=u.id AND a.entity_type='account' WHERE u.id=$1`, u.ID).Scan(&id, &account, &handle, &title, &stamp, &updated, &accountUpdated))
		require.Equal(t, u.AccountID, account)
		require.Equal(t, u.Handle, handle)
		require.Equal(t, u.Title, title)
		require.Equal(t, time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC), stamp.UTC())
		require.Equal(t, time.Date(2021, 2, 3, 4, 5, 6, 0, time.UTC), updated.UTC())
		require.Equal(t, time.Date(2022, 3, 4, 5, 6, 7, 0, time.UTC), accountUpdated.UTC())
	}
	var bindings, confirmed, spaces int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM identity_binding),(SELECT count(*) FROM identity_binding WHERE provider_confirmed),(SELECT count(*) FROM space)`).Scan(&bindings, &confirmed, &spaces))
	require.Equal(t, 1, bindings)
	require.Zero(t, confirmed)
	require.Equal(t, len(f.spaces), spaces)
	var plans int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM plan_assignment WHERE target_entity_id IN(SELECT id FROM account)`).Scan(&plans))
	require.Equal(t, len(f.users), plans)
	var selfOwners, hostOwners int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FILTER(WHERE resource_id=$1),count(*) FILTER(WHERE resource_id=$2 AND expires_at IS NULL AND granted_via IS NULL) FROM credential WHERE actor_id=$1 AND role::text='owner'`, f.users[1].ID, f.users[1].AccountID).Scan(&selfOwners, &hostOwners))
	require.Equal(t, 1, selfOwners)
	require.Equal(t, 1, hostOwners)
	var issuer uuid.UUID
	var expires time.Time
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT issued_by,expires_at FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, f.users[0].ID, f.users[0].AccountID).Scan(&issuer, &expires))
	require.Equal(t, f.users[0].ID, issuer)
	require.Equal(t, time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), expires.UTC())
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct {
		Counts map[string]struct {
			Read, Written, Skipped int64
			SkippedIDs, AlteredIDs []uuid.UUID
		}
		WallSeconds float64
	}
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 2, report.Counts["source_census/user"].Read)
	require.EqualValues(t, 2, report.Counts["user"].Written)
	require.EqualValues(t, 1, report.Counts["source_census/credential"].Skipped)
	require.Greater(t, report.WallSeconds, 0.0)
	var disabled int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O'`).Scan(&disabled))
	require.Zero(t, disabled)
}

func (f *importFixture) fileBucket(t *testing.T, owner uuid.UUID) uuid.UUID {
	t.Helper()
	bucket := uuid.New()
	_, err := f.source.Exec(t.Context(), `WITH bucket AS (INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize") VALUES($1,1,'',0) RETURNING id)
 UPDATE profile SET "storageBucketId"=bucket.id FROM bucket WHERE profile.id=COALESCE(
 (SELECT a."profileId" FROM space s JOIN space_about a ON a.id=s."aboutId" WHERE s.id=$2),
 (SELECT "profileId" FROM actor WHERE id=$2))`, bucket, owner)
	require.NoError(t, err)
	return bucket
}

func (f *importFixture) fileVisual(t *testing.T, owner uuid.UUID, role, uri string, order *int) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO visual(id,version,name,uri,"profileId","minWidth","maxWidth","minHeight","maxHeight","aspectRatio","allowedTypes","alternativeText","sortOrder","createdDate")
 SELECT $1,1,$3,$4,COALESCE((SELECT a."profileId" FROM space s JOIN space_about a ON a.id=s."aboutId" WHERE s.id=$2),
 (SELECT "profileId" FROM actor WHERE id=$2),(SELECT "profileId" FROM memo WHERE id=$2)),0,1000,0,1000,1,'image/png',' Exact alt ',$5,'2013-04-05T06:07:08Z'`, id, owner, role, uri, order)
	require.NoError(t, err)
	return id
}

func TestImporterFilesPreserveFactsCopiesAndSourceLoss(t *testing.T) {
	f := newImportFixture(t, "File parent")
	org := f.addOrganization(t, "File organization", "file-organization", `{}`, `{"value":"notVerified"}`)
	userBucket, orgBucket := f.fileBucket(t, f.users[0].ID), f.fileBucket(t, org.ID)
	_, err := f.source.Exec(t.Context(), `WITH g AS (INSERT INTO storage_aggregator(id,version,type,"directStorageId") VALUES($1,1,'organization',$2) RETURNING id),
 p AS (UPDATE profile SET "storageBucketId"=NULL WHERE id=(SELECT "profileId" FROM actor WHERE id=$3))
 UPDATE organization SET "storageAggregatorId"=(SELECT id FROM g) WHERE id=$3`, uuid.New(), orgBucket, org.ID)
	require.NoError(t, err)
	data := []byte("identical immutable source bytes\x00\xff")
	orgData := []byte("organization bytes")
	digest, orgDigest := sha3.Sum256([]byte("legacy locator is not an attestation of the stored body")), sha3.Sum256(orgData)
	key, orgKey := hex.EncodeToString(digest[:]), hex.EncodeToString(orgDigest[:])
	volume, targets := filepath.Join(f.dir, "blobs"), []string{filepath.Join(f.dir, "targets", "fixture"), filepath.Join(f.dir, "targets", "second")}
	require.NoError(t, os.Mkdir(targets[1], 0o700))
	settings, err := json.Marshal([]map[string]string{
		{"Name": "fixture", "Kind": "fs", "Endpoint": targets[0]},
		{"Name": "second", "Kind": "fs", "Endpoint": targets[1]},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "storage.json"), settings, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(volume, key), data, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(volume, orgKey), orgData, 0o600))
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	creators := []uuid.UUID{uuid.New(), uuid.New()}
	for i, id := range ids {
		var creator *uuid.UUID
		if i < 2 {
			creator = &creators[i]
		} else if i == 3 {
			creator = &f.users[0].ID
		}
		bucket, locator := userBucket, key
		if i == 3 {
			bucket, locator = orgBucket, orgKey
		}
		if i == 4 {
			locator = strings.Repeat("0", 64)
		}
		_, err := f.source.Exec(t.Context(), `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy","createdDate",content_metadata)
 VALUES($1,1,$2,$3,$4,'image/png',37,$5,'2012-03-04T05:06:07Z','{"imageWidth":12,"imageHeight":6,"sourceFact":" exact "}')`, id, bucket, locator, fmt.Sprintf("Original %d.png", i), creator)
		require.NoError(t, err)
	}
	local := func(id uuid.UUID) string { return "/api/private/rest/storage/document/" + id.String() }
	f.fileVisual(t, f.users[0].ID, "avatar", local(ids[0]), nil)
	f.fileVisual(t, f.spaces[2], "avatar", local(ids[0]), nil)
	f.fileVisual(t, f.spaces[2], "banner", local(ids[0]), nil)
	position := 9
	f.fileVisual(t, f.users[0].ID, "card", local(ids[1]), &position)
	f.fileVisual(t, f.users[0].ID, "banner", local(ids[2]), nil)
	f.fileVisual(t, org.ID, "avatar", local(ids[3]), nil)
	absent := uuid.New()
	absentVisual := f.fileVisual(t, f.spaces[3], "card", local(absent), nil)
	lostVisual := f.fileVisual(t, f.spaces[3], "avatar", local(ids[4]), nil)
	f.fileVisual(t, f.spaces[4], "card", "", nil)
	var before, after string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5((SELECT jsonb_agg(f ORDER BY id) FROM file f)::text||(SELECT jsonb_agg(v ORDER BY id) FROM visual v)::text)`).Scan(&before))
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5((SELECT jsonb_agg(f ORDER BY id) FROM file f)::text||(SELECT jsonb_agg(v ORDER BY id) FROM visual v)::text)`).Scan(&after))
	require.Equal(t, before, after)
	var unattached int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE attachment_state<>'attached'`).Scan(&unattached))
	require.Zero(t, unattached) // the import attaches every legacy file
	for i, id := range ids[:4] {
		var name, mime, hash, fact string
		var creator, bucket uuid.UUID
		var stamp time.Time
		var size int64
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT name,mime,encode(content_hash,'hex'),content_metadata->>'sourceFact',created_by,bucket_id,created_at,size FROM file WHERE id=$1`, id).Scan(&name, &mime, &hash, &fact, &creator, &bucket, &stamp, &size))
		require.Equal(t, fmt.Sprintf("Original %d.png", i), name)
		require.Equal(t, "image/png", mime)
		require.Equal(t, " exact ", fact)
		require.Equal(t, time.Date(2012, 3, 4, 5, 6, 7, 0, time.UTC), stamp.UTC())
		var blobName string
		var present []string
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT b.name,array_agg(r.target ORDER BY r.target) FROM blob b
 JOIN blob_replica r USING(content_hash) WHERE b.content_hash=decode($1,'hex') AND b.committed AND r.state='present' GROUP BY b.name`, hash).Scan(&blobName, &present))
		wantKey, wantBody, wantBucket := key, data, f.users[0].ID
		if i == 3 {
			wantKey, wantBody, wantBucket = orgKey, orgData, org.ID
		}
		require.NotEqual(t, wantKey, blobName, "the legacy key only locates the source; the blob takes the one naming scheme")
		require.NoError(t, storage.ValidateBlobName(blobName))
		require.Equal(t, []string{"fixture", "second"}, present)
		require.Equal(t, wantBucket, bucket)
		for _, root := range targets {
			body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(storage.BlobPath(blobName)))) //nolint:gosec // validated blob name under a fixture target
			require.NoError(t, err)
			sha := sha256.Sum256(body)
			require.Equal(t, hex.EncodeToString(sha[:]), hash)
			require.NoFileExists(t, filepath.Join(root, filepath.FromSlash(storage.BlobPath(wantKey))))
			require.Equal(t, wantBody, body)
			require.EqualValues(t, len(body), size)
		}
		if i < 2 {
			require.Equal(t, creators[i], creator)
		} else if i == 3 {
			require.Equal(t, f.users[0].ID, creator)
		}
	}
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 5, report.Counts["file"].Read)
	require.EqualValues(t, 4, report.Counts["file"].Written)
	require.EqualValues(t, 5, report.Counts["canonical_file"].Written)
	require.EqualValues(t, 5, report.Counts["file_ref"].Written)
	for _, ownerType := range []string{"user", "organization", "space"} {
		require.EqualValues(t, 1, report.Counts["mxc_avatar/"+ownerType].Written)
	}
	var locators int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM link l
 JOIN profile p ON p.entity_id=l.owner_entity_id AND p.avatar_file_id=l.file_id
 JOIN file r ON r.owner_entity_id=p.entity_id AND r.id=p.avatar_file_id
 WHERE l.role=link_protocol_role('mxc_avatar') AND l.uri='mxc://core/'||l.id`).Scan(&locators))
	require.Equal(t, 3, locators)
	copies := report.Counts["import_created_file/copy"].AlteredIDs
	require.Len(t, copies, 1)
	require.Equal(t, uuid.Version(7), copies[0].Version())
	require.Equal(t, []receipt.FileCopy{{
		SourceID: ids[0], TargetID: copies[0],
		OwnerID: f.importedSpaceID(t, f.spaces[2]), Reason: "additional_owner",
	}}, report.Counts["import_created_file/copy"].FileCopies)
	var valid bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT c.bucket_id=$2 AND (c.name,c.mime,c.content_metadata,c.created_by,c.created_at,c.content_hash)=(f.name,f.mime,f.content_metadata,f.created_by,f.created_at,f.content_hash)
 AND c.owner_entity_id=$2
 AND (SELECT avatar_file_id=c.id AND banner_file_id=c.id FROM profile WHERE entity_id=$2)
 FROM file c CROSS JOIN file f WHERE c.id=$1 AND f.id=$3`, copies[0], f.importedSpaceID(t, f.spaces[2]), ids[0]).Scan(&valid))
	require.True(t, valid)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM profile p
 CROSS JOIN LATERAL (VALUES (p.avatar_file_id,p.avatar_alt),(p.banner_file_id,p.banner_alt),(p.card_file_id,p.card_alt)) slot(id,alt)
 JOIN file f ON f.id=slot.id WHERE slot.alt IS DISTINCT FROM ' Exact alt ' OR (f.content_metadata->>'imageAspectRatio')::numeric IS DISTINCT FROM 1)
 AND EXISTS(SELECT FROM file f JOIN entity_marker m ON m.entity_id=f.created_by WHERE f.id=$1 AND m.name='legacy-unrecorded-creator')`, ids[2]).Scan(&valid))
	require.True(t, valid)
	for _, id := range creators {
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity e JOIN parked_actor p USING(id) WHERE e.id=$1 AND e.entity_type='parked_actor' AND p.mode='scrub')`, id).Scan(&valid))
		require.True(t, valid)
	}
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM file WHERE id=ANY($1)) AND NOT EXISTS(SELECT FROM file WHERE owner_entity_id=$2)
 AND (SELECT count(*) FROM blob)=2 AND (SELECT count(*) FROM blob_replica WHERE state='present')=4
 AND NOT EXISTS(SELECT FROM blob_replica WHERE state<>'present')
 AND NOT EXISTS(SELECT FROM storage_bucket WHERE quota_bytes IS NOT NULL)
 AND NOT EXISTS(SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgenabled='D')`, []uuid.UUID{ids[4], absent}, f.importedSpaceID(t, f.spaces[3])).Scan(&valid))
	require.True(t, valid)
	require.Equal(t, []string{key}, report.Counts["EXT02/legacy_volume_name_mismatch"].SourceObjectKeys)
	require.Equal(t, []string{strings.Repeat("0", 64)}, report.Counts["EXT02/legacy_missing"].SourceObjectKeys)
	require.Contains(t, report.Counts["file_source_loss/source_record_absent/files"].SkippedIDs, absent)
	require.Contains(t, report.Counts["file_source_loss/source_record_absent/visuals"].SkippedIDs, absentVisual)
	require.Contains(t, report.Counts["file_source_loss/source_bytes_unavailable/visuals"].SkippedIDs, lostVisual)
}

func TestImporterResealsPersonaSecretPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Encrypted persona")
	legacyKey := bytes.Repeat([]byte{0x19}, 32)
	targetKey := bytes.Repeat([]byte{0x42}, 32)
	plaintext := "fixture-secret"
	block, err := aes.NewCipher(legacyKey)
	require.NoError(t, err)
	iv := make([]byte, aes.BlockSize)
	_, err = rand.Read(iv)
	require.NoError(t, err)
	padding := aes.BlockSize - len(plaintext)%aes.BlockSize
	ciphertext := append([]byte(plaintext), bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, ciphertext)
	mac := hmac.New(sha256.New, legacyKey)
	mac.Write(ciphertext)
	mac.Write(iv)
	envelope, err := json.Marshal(map[string][]byte{"iv": iv, "cipherText": ciphertext, "hmac": mac.Sum(nil)})
	require.NoError(t, err)
	encoded := base64.StdEncoding.EncodeToString(envelope)
	personaID := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO ai_persona(id,version,engine,prompt,"externalConfig")
 VALUES($1,1,'generic-openai','[]',jsonb_build_object('apiKey',$2::text)::text)`, personaID, encoded)
	require.NoError(t, err)
	f.bindDSNs(t)

	legacyPath, targetPath := filepath.Join(f.dir, "legacy.key"), filepath.Join(f.dir, "target.keys")
	require.NoError(t, os.WriteFile(legacyPath, legacyKey, 0o600))
	encodedTarget := base64.StdEncoding.EncodeToString(targetKey)
	keyring, err := json.Marshal(map[string]string{"2": encodedTarget})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(targetPath, keyring, 0o600))
	t.Setenv("SECRETBOX_ACTIVE_VERSION", "2")
	_, err = f.run(t)
	require.ErrorContains(t, err, "--legacy-encryption-key-file is required")
	_, err = f.run(t, "--legacy-encryption-key-file", legacyPath)
	require.ErrorContains(t, err, "--target-secretbox-key-file is required")
	args := []string{"--legacy-encryption-key-file", legacyPath, "--target-secretbox-key-file", targetPath}
	require.NoError(t, os.Chmod(targetPath, 0o644)) // #nosec G302 -- the refused group-readable key file is the case under test.
	_, err = f.run(t, args...)
	require.ErrorContains(t, err, "--target-secretbox-key-file requires a regular file with mode 0600")
	require.NoError(t, os.Chmod(targetPath, 0o600))
	_, err = os.Stat(f.output)
	require.ErrorIs(t, err, os.ErrNotExist)
	var uninitialized bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT to_regclass('public.entity') IS NULL`).Scan(&uninitialized))
	require.True(t, uninitialized)

	output, err := f.run(t, args...)
	require.NoError(t, err, "%s", output)
	var secretID uuid.UUID
	var sealed []byte
	var storedConfig string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT s.id,s.ciphertext,p.config::text
 FROM ai_persona p JOIN secret s ON s.owner_entity_id=p.id AND s.id=(p.config#>>'{external,secret_id}')::uuid
 WHERE p.id=$1 AND s.kind='api_key'`, personaID).Scan(&secretID, &sealed, &storedConfig))
	key, err := secretbox.NewKey(2, targetKey)
	require.NoError(t, err)
	opened, err := secretbox.Open(map[byte]secretbox.Key{2: key}, secretID, sealed)
	require.NoError(t, err)
	require.Equal(t, plaintext, string(opened))
	receipt, err := os.ReadFile(f.output)
	require.NoError(t, err)
	for _, value := range []string{plaintext, encoded, encodedTarget, base64.StdEncoding.EncodeToString(legacyKey)} {
		require.NotContains(t, string(output), value)
		require.NotContains(t, string(receipt), value)
		require.NotContains(t, storedConfig, value)
	}
}

func TestImporterExternalImageRequiresImagingArtifact(t *testing.T) {
	f := newImportFixture(t, "Image artifact parent")
	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 12, 6))))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			_, _ = w.Write([]byte("not an image"))
			return
		}
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(imageBytes.Bytes())
	}))
	defer server.Close()
	f.fileVisual(t, f.users[0].ID, "avatar", server.URL, nil)
	invalid := f.fileVisual(t, f.spaces[2], "card", server.URL+"/broken", nil)
	missing := f.fileVisual(t, f.spaces[3], "banner", server.URL+"/missing", nil)
	f.bindDSNs(t)
	output, err := f.run(t)
	if errors.Is(err, app.ErrImagingUnavailable) {
		var files int
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM file`).Scan(&files))
		require.Zero(t, files)
		require.NotContains(t, string(output), "import complete")
		_, err := os.Stat(f.output)
		require.ErrorIs(t, err, os.ErrNotExist)
		return
	}
	require.NoError(t, err, string(output))
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 1, report.Counts["import_created_file/picture"].Written)
	require.Equal(t, []uuid.UUID{invalid}, report.Counts["file_source_loss/invalid_picture/visuals"].SkippedIDs)
	require.Equal(t, []uuid.UUID{missing}, report.Counts["file_source_loss/fetch_failed/visuals"].SkippedIDs)
}

func TestImporterFileOperatorFailuresRollbackParentWrites(t *testing.T) {
	for _, failure := range []string{"missing-storage-config", "invalid-storage-config", "no-target", "missing-storage-root", "invalid-storage-root"} {
		t.Run(failure, func(t *testing.T) {
			f := newImportFixture(t, "Failed file invocation parent")
			f.bindDSNs(t)
			switch failure {
			case "missing-storage-config":
				require.NoError(t, os.Remove(filepath.Join(f.dir, "storage.json")))
			case "invalid-storage-config":
				require.NoError(t, os.WriteFile(filepath.Join(f.dir, "storage.json"), []byte("not JSON"), 0o600))
			case "no-target":
				require.NoError(t, os.WriteFile(filepath.Join(f.dir, "storage.json"), []byte("[]"), 0o600))
			case "missing-storage-root":
				require.NoError(t, os.Remove(filepath.Join(f.dir, "targets", "fixture")))
			case "invalid-storage-root":
				require.NoError(t, os.Remove(filepath.Join(f.dir, "targets", "fixture")))
				require.NoError(t, os.WriteFile(filepath.Join(f.dir, "targets", "fixture"), []byte("not a directory"), 0o600))
			}
			output, err := f.run(t)
			require.Error(t, err)
			require.NotContains(t, string(output), "import complete")
			f.requireNothingCommitted(t)
			if failure == "missing-storage-root" {
				require.NoDirExists(t, filepath.Join(f.dir, "targets", "fixture"), "a missing destination is refused, never created")
			}
		})
	}
}

func TestImporterTitleShorteningPublicCommand(t *testing.T) {
	base := strings.Repeat("界", 128)
	f := newImportFixture(t, base, base, base+"a", base+"b", strings.Repeat("x", 129))
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	var titles []string
	rows, err := f.target.Query(t.Context(), `SELECT display_name FROM profile WHERE entity_id IN(SELECT id FROM "user") ORDER BY entity_id`)
	require.NoError(t, err)
	for rows.Next() {
		var title string
		require.NoError(t, rows.Scan(&title))
		require.LessOrEqual(t, utf8.RuneCountInString(title), 128)
		titles = append(titles, title)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.ElementsMatch(t, []string{base, base, strings.Repeat("界", 126) + "#1", strings.Repeat("界", 126) + "#2", strings.Repeat("x", 128)}, titles)
}

func TestImporterExistingDatabaseRefusalPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Existing target user")
	f.addOrganization(t, "Source organization", "source-organization", `{}`, `{"value":"notVerified"}`)
	sourceBefore := f.preparationSnapshot(t)
	f.target = testkit.RegistryDatabase(t)
	f.bindDSNs(t)
	var before, after int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity`).Scan(&before))
	data, err := f.run(t)
	require.Error(t, err)
	require.Contains(t, string(data), "empty target database")
	require.Equal(t, sourceBefore, f.preparationSnapshot(t))
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity`).Scan(&after))
	require.Equal(t, before, after)
	var classified bool
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM pg_namespace WHERE nspname='admitted')`).Scan(&classified))
	require.False(t, classified)
	_, err = os.Stat(f.output)
	require.True(t, os.IsNotExist(err))
}

func TestImportedDataAndCredentialKeeper(t *testing.T) {
	f := newImportFixture(t, "Exact data user", "Sparse user")
	u := f.users[0]
	_, err := f.source.Exec(t.Context(), `UPDATE actor SET "nameID"='settings' WHERE id=$1`, u.ID)
	require.NoError(t, err)
	platformGrant := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,'platform-resource-admin','',$2)`, platformGrant, u.ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE actor SET "createdDate"='2011-02-03' WHERE id=$1`, u.AccountID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE user_settings SET dashboard='{"activityView":false}',notification=jsonb_set(notification,'{sound}','{"chatMessage":false,"inAppNotification":false}'),communication='{"allowOtherUsersToSendMessages":false}',"languageOfferAnswered"=true WHERE id=(SELECT "settingsId" FROM "user" WHERE id=$1)`, u.ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE "user" SET "serviceProfile"=true,phone='123' WHERE id=$1`, u.ID)
	require.NoError(t, err)
	keeper := uuid.UUID{15: 1}
	require.NoError(t, f.source.QueryRow(t.Context(), `UPDATE credential SET id=$2,"createdDate"='2010-01-01' WHERE type='account-admin' AND "actorId"=$1 RETURNING id`, u.ID, keeper).Scan(&keeper))
	tied := uuid.UUID{15: 2}
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId","createdDate") VALUES($1,1,'account-admin',$2::uuid::text,$3,'2010-01-01')`, tied, u.AccountID, u.ID)
	require.NoError(t, err)
	duplicate := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId","createdDate") VALUES($1,1,'account-admin',$2::uuid::text,$3,'2020-01-01')`, duplicate, u.AccountID, u.ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `DELETE FROM credential WHERE type='user-self' AND "actorId"=$1`, f.users[1].ID)
	require.NoError(t, err)
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	var stamp time.Time
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT created_at FROM entity WHERE id=$1`, u.AccountID).Scan(&stamp))
	require.Equal(t, time.Date(2011, 2, 3, 0, 0, 0, 0, time.UTC), stamp.UTC())
	var id uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT id,created_at FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, u.ID, u.AccountID).Scan(&id, &stamp))
	require.Equal(t, keeper, id)
	require.Equal(t, time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC), stamp.UTC())
	var email, first, last, phone, status string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT email,first_name,last_name,phone,status::text FROM "user" WHERE id=$1`, u.ID).Scan(&email, &first, &last, &phone, &status))
	require.Equal(t, []string{"fixture0@example.test", "First", "Last", "123", "active"}, []string{email, first, last, phone, status})
	var platformMapped bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT resource_id=platform_id() FROM credential WHERE id=$1 AND role::text='resource-admin'`, platformGrant).Scan(&platformMapped))
	require.True(t, platformMapped)
	var expectedHandle, handle string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT handle_candidate('settings',1),handle FROM entity WHERE id=$1`, u.ID).Scan(&expectedHandle, &handle))
	require.Equal(t, expectedHandle, handle)
	var prefs map[string]any
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='user_settings'`, u.ID).Scan(&prefs))
	require.Equal(t, map[string]any{"dashboard": map[string]any{"activity_view": false}, "notification_sounds": map[string]any{"chat_message": false, "in_app": false}, "language_offer_answered": true}, prefs)
	var service bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT value='true'::jsonb FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='service_profile'`, u.ID).Scan(&service))
	require.True(t, service)
	var contact string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND fact_id='contact'`, u.ID).Scan(&contact))
	require.Equal(t, "nobody", contact) // the contact fact is the one copy
	var n int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id=$1 AND role::text='owner'`, f.users[1].ID).Scan(&n))
	require.Equal(t, 1, n)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.Contains(t, string(raw), duplicate.String())
	require.Contains(t, string(raw), tied.String())
	var report struct {
		Counts map[string]struct{ AlteredIDs []uuid.UUID }
	}
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Contains(t, report.Counts["handle/served_url"].AlteredIDs, u.ID)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND fact_id='contact'`, f.users[1].ID).Scan(&contact))
	require.Equal(t, "any_registered", contact) // no legacy preference: the fact type's default
}

func TestImportAboutFacets(t *testing.T) {
	f := newImportFixture(t, "Facets parent user", "Facets hosting user")
	org := f.addOrganization(t, "Facets organization", "facets-organization", `{}`, `{"value":"notVerified"}`)
	stamp := time.Date(2013, 4, 5, 6, 7, 8, 234567000, time.UTC)
	_, err := f.source.Exec(t.Context(), `UPDATE space_about a SET why='',who='# Original **who**',"updatedDate"=$2
 FROM space s WHERE s.id=$1 AND a.id=s."aboutId"`, f.spaces[0], stamp)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE space_about a SET why=NULL,who='',"updatedDate"=$2
 FROM space s WHERE s.id=$1 AND a.id=s."aboutId"`, f.spaces[1], stamp.Add(time.Hour))
	require.NoError(t, err)
	groups := []struct {
		id               uuid.UUID
		owner            int
		label, mode      string
		values, selected string
		visible          bool
		order            int
	}{
		{uuid.New(), 0, "  FÖÖ\u00a0  Bar  ", "single-select", `[{"id":"first/opaque","label":"Alpha"},{"id":"second:opaque","label":"Beta"}]`, `["second:opaque"]`, false, 7},
		{uuid.New(), 1, "FÖÖ Bar", "multi-select", `[{"id":"a","label":"Alpha"},{"id":"b","label":"Bé"},{"id":"c","label":"Gamma"}]`, `["c","a"]`, true, 3},
		{uuid.New(), 0, "Unselected", "multi-select", `[{"id":"not-a-uuid","label":"Kept value"}]`, `[]`, true, 42},
	}
	for _, g := range groups {
		_, err = f.source.Exec(t.Context(), `INSERT INTO classification_entry(id,version,"displayLabel",cardinality,"valueSet","selectedValueIDs",display,"sortOrder","spaceAboutId")
 SELECT $1,1,$2,$3,$4,$5,$6,$7,"aboutId" FROM space WHERE id=$8`, g.id, g.label, g.mode, g.values, g.selected, g.visible, g.order, f.spaces[g.owner])
		require.NoError(t, err)
	}
	tagIDs := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	tags := []struct {
		owner        int
		name, values string
	}{
		{0, "default", "Straße,STRASSE,e\u0301,É,  Blue  sky "},
		{1, "DEFAULT", "STRASSE,é,blue sky"},
		{0, "callout-group", "Discarded group"},
		{1, "OrganizationRoles", "Discarded role"},
	}
	for i, tag := range tags {
		_, err = f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1,1,$2,'freeform',$3,a."profileId" FROM space s JOIN space_about a ON a.id=s."aboutId" WHERE s.id=$4`, tagIDs[i], tag.name, tag.values, f.spaces[tag.owner])
		require.NoError(t, err)
	}
	for owner, name := range map[uuid.UUID]string{f.users[0].ID: "skills", org.ID: "capabilities"} { // PRO05
		_, err = f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1,1,$3,'freeform','Imported actor tags',"profileId" FROM actor WHERE id=$2`, uuid.New(), owner, name)
		require.NoError(t, err)
	}
	empty := ""
	links := []struct {
		id, owner        uuid.UUID
		title, uri, role string
		description      *string
	}{
		{uuid.New(), f.spaces[0], "LiNkEdIn", "https://example.test/Original?Case=Keep", "linkedin", nil},
		{uuid.New(), f.spaces[1], "BsKy", "https://example.test/Bsky", "bsky", &empty},
		{uuid.New(), f.spaces[1], "GITHUB", "https://example.test/GitHub", "github", nil},
		{uuid.New(), f.spaces[0], "Docs & notes", "https://example.test/a?q=One#Two", "reference", &empty},
		{uuid.New(), f.spaces[0], "Empty ordinary", "", "reference", nil},
		{uuid.New(), f.spaces[0], "linkedin", "", "linkedin", nil},
		{uuid.New(), f.spaces[1], "github", "", "github", nil},
		{uuid.New(), f.users[0].ID, "Original user reference", "https://example.test/User", "reference", nil},
		{uuid.New(), f.users[0].ID, "linkedin", "https://example.test/UserSocial", "linkedin", nil},
		{uuid.New(), f.users[0].ID, "github", "", "github", nil},
		{uuid.New(), org.ID, "Original organization reference", "https://example.test/Organization", "reference", nil},
		{uuid.New(), org.ID, "linkedin", "https://example.test/OrganizationSocial", "linkedin", nil},
		{uuid.New(), org.ID, "github", "", "github", nil},
	}
	for _, ref := range links {
		_, err = f.source.Exec(t.Context(), `INSERT INTO reference(id,version,name,uri,description,"createdDate","profileId")
 SELECT $1,1,$2,$3,$4,$5,CASE WHEN a.type='space' THEN sa."profileId" ELSE a."profileId" END
 FROM actor a LEFT JOIN space s ON s.id=a.id LEFT JOIN space_about sa ON sa.id=s."aboutId" WHERE a.id=$6`, ref.id, ref.title, ref.uri, ref.description, stamp, ref.owner)
		require.NoError(t, err)
	}
	accountProfile := uuid.New()
	_, err = f.source.Exec(t.Context(), `WITH p AS (INSERT INTO profile(id,version,"displayName",type) VALUES($1,1,'Imported account profile','account') RETURNING id)
 UPDATE actor SET "profileId"=p.id FROM p WHERE actor.id=$2`, accountProfile, f.users[0].AccountID)
	require.NoError(t, err)
	unselected := []uuid.UUID{uuid.New(), uuid.New()}
	for i, owner := range []uuid.UUID{f.users[0].AccountID, f.spaces[0]} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO reference(id,version,name,uri,"profileId")
 SELECT $1,1,'Not the selected Space About','https://example.test/NotSelected',"profileId" FROM actor WHERE id=$2`, unselected[i], owner)
		require.NoError(t, err)
	}
	const childHash = `SELECT md5(string_agg(kind||payload::text,E'\n' ORDER BY kind,id)) FROM (
 SELECT 'purpose' kind,id,to_jsonb(t) payload FROM space_about t UNION ALL SELECT 'classification',id,to_jsonb(t) FROM classification_entry t
 UNION ALL SELECT 'tagset',id,to_jsonb(t) FROM tagset t UNION ALL SELECT 'reference',id,to_jsonb(t) FROM reference t) original`
	var before, after, sourcePurpose, targetPurpose string
	require.NoError(t, f.source.QueryRow(t.Context(), childHash).Scan(&before))
	held := f.preparationSnapshot(t)[2]
	f.bindDSNs(t)
	started := time.Now()
	command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and isolated synthetic fixture.
	output, err := command.CombinedOutput()
	finished := time.Now()
	require.NoError(t, err, string(output))
	require.NoError(t, f.source.QueryRow(t.Context(), childHash).Scan(&after))
	require.Equal(t, before, after)
	require.Equal(t, held, f.preparationSnapshot(t)[2])
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT jsonb_object_agg(m.target_id,jsonb_build_object('why',a.why,'who',a.who,'updated',a."updatedDate" AT TIME ZONE 'UTC'))
 FROM space s JOIN space_about a ON a.id=s."aboutId"
 JOIN import_mapping.entity_ids m ON m.source_table='space' AND m.source_id=s.id`).Scan(&sourcePurpose))
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_object_agg(a.entity_id,jsonb_build_object('why',value->'why','who',value->'who','updated',a.updated_at AT TIME ZONE 'UTC'))
 FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id WHERE t.namespace='core' AND t.name='purpose'`).Scan(&targetPurpose))
	require.JSONEq(t, sourcePurpose, targetPurpose)
	for _, g := range groups {
		var owner uuid.UUID
		var name string
		var settings json.RawMessage
		var choices, selected []string
		var ids []uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT owner_entity_id,name,settings FROM choice_set WHERE id=$1`, g.id).Scan(&owner, &name, &settings))
		require.Equal(t, f.importedSpaceID(t, f.spaces[g.owner]), owner)
		require.Equal(t, kind.ChoiceKey(g.label), name)
		maximum, selection := any(nil), "many"
		if g.mode == "single-select" {
			maximum, selection = 1, "one"
		}
		want, err := json.Marshal(map[string]any{"display_label": g.label, "selection": selection, "max": maximum, "visible": g.visible, "order": g.order})
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(settings))
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(value ORDER BY sort_order),array_agg(id ORDER BY sort_order) FROM choice WHERE choice_set_id=$1`, g.id).Scan(&choices, &ids))
		var values []struct{ ID, Label string }
		require.NoError(t, json.Unmarshal([]byte(g.values), &values))
		expected := make([]string, 0, len(values))
		labels := map[string]string{}
		for _, v := range values {
			expected = append(expected, v.Label)
			labels[v.ID] = v.Label
		}
		require.Equal(t, expected, choices)
		for _, id := range ids {
			require.Equal(t, uuid.Version(7), id.Version())
		}
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT ARRAY(SELECT c.value FROM label l JOIN choice c ON c.id=l.value_id WHERE c.choice_set_id=$1 ORDER BY l.sort_order)`, g.id).Scan(&selected))
		var keys []string
		require.NoError(t, json.Unmarshal([]byte(g.selected), &keys))
		expected = make([]string, 0, len(keys))
		for _, key := range keys {
			expected = append(expected, labels[key])
		}
		require.Equal(t, expected, selected)
	}
	targetSpaces := []uuid.UUID{f.importedSpaceID(t, f.spaces[0]), f.importedSpaceID(t, f.spaces[1])}
	for i, want := range [][]string{{"Straße", "e\u0301", "  Blue  sky "}, {"STRASSE", "é", "blue sky"}} {
		var got []string
		var set uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT s.id,ARRAY(SELECT c.value FROM choice c JOIN label l ON l.value_id=c.id WHERE c.choice_set_id=s.id ORDER BY l.sort_order)
 FROM choice_set s JOIN attribute_type t ON t.id=s.attribute_type_id WHERE s.owner_entity_id=$1 AND t.namespace='core' AND t.name='tags'`, targetSpaces[i]).Scan(&set, &got))
		require.Equal(t, uuid.Version(7), set.Version())
		require.Equal(t, want, got)
	}
	for _, ref := range links[:5] {
		var owner uuid.UUID
		var title, uri, role string
		var description *string
		var at time.Time
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT l.owner_entity_id,l.title,l.uri,l.description,l.created_at,t.name FROM link l JOIN attribute_type t ON t.id=l.role WHERE l.id=$1`, ref.id).Scan(&owner, &title, &uri, &description, &at, &role))
		require.Equal(t, f.importedSpaceID(t, ref.owner), owner)
		require.Equal(t, ref.title, title)
		require.Equal(t, ref.uri, uri)
		require.Equal(t, ref.role, role)
		require.Equal(t, ref.description, description)
		require.True(t, stamp.Equal(at))
	}
	actorOwners := []uuid.UUID{f.users[0].ID, org.ID}
	var sourceReferences, targetReferences string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT jsonb_agg(jsonb_build_array(r.id,a.id,r.name,r.uri,r.description,
 r."createdDate"::timestamptz AT TIME ZONE 'UTC',CASE WHEN lower(r.name) IN ('linkedin','bsky','github') THEN lower(r.name) ELSE 'reference' END) ORDER BY r.id)
 FROM reference r JOIN actor a ON a."profileId"=r."profileId" WHERE a.id=ANY($1)
 AND NOT (lower(r.name) IN ('linkedin','bsky','github') AND r.uri='')`, actorOwners).Scan(&sourceReferences))
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_agg(jsonb_build_array(l.id,l.owner_entity_id,l.title,l.uri,l.description,
 l.created_at AT TIME ZONE 'UTC',t.name) ORDER BY l.id)
 FROM link l JOIN attribute_type t ON t.id=l.role WHERE l.owner_entity_id=ANY($1)`, actorOwners).Scan(&targetReferences))
	require.JSONEq(t, sourceReferences, targetReferences)
	var absent, disabled, credentials int
	var construction, unrecorded bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM link WHERE id=ANY($1)`, []uuid.UUID{unselected[1], links[5].id, links[6].id, links[9].id, links[12].id}).Scan(&absent)) // PRO07: the account About link (unselected[0]) is imported
	require.Zero(t, absent)
	var actorSets int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM choice_set WHERE owner_entity_id=ANY($1)`, []uuid.UUID{f.users[0].ID, org.ID}).Scan(&actorSets))
	require.Equal(t, 2, actorSets) // PRO05: user skills and organization capabilities
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O'`).Scan(&disabled))
	require.Zero(t, disabled)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT bool_and(l.actor_id IS NULL AND l.created_at BETWEEN $1 AND $2) FROM label l JOIN choice c ON c.id=l.value_id
 JOIN choice_set s ON s.id=c.choice_set_id WHERE s.owner_entity_id=ANY($3)`, started, finished, targetSpaces).Scan(&construction))
	require.True(t, construction)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT bool_and(a.updated_by=m.entity_id) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 CROSS JOIN entity_marker m WHERE t.name='purpose' AND t.namespace='core' AND m.name='legacy-unrecorded-updater')
 AND (SELECT bool_and(c.created_by=m.entity_id) FROM choice c JOIN choice_set s ON s.id=c.choice_set_id CROSS JOIN entity_marker m WHERE s.owner_entity_id=ANY($1) AND m.name='legacy-unrecorded-creator')
 AND (SELECT bool_and(l.file_id IS NULL AND l.created_by=m.entity_id) FROM link l CROSS JOIN entity_marker m WHERE l.owner_entity_id=ANY($1) AND m.name='legacy-unrecorded-creator')`, targetSpaces).Scan(&unrecorded))
	require.True(t, unrecorded)
	for i, owner := range targetSpaces {
		var title, handle string
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT p.display_name,e.handle FROM profile p JOIN entity e ON e.id=p.entity_id WHERE p.entity_id=$1`, owner).Scan(&title, &handle))
		require.Equal(t, fmt.Sprintf("Imported space %02d", i), title)
		require.Equal(t, fmt.Sprintf("source-space-%02d", i), handle)
	}
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct {
		Counts      actors.Report
		WallSeconds float64
	}
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Positive(t, report.WallSeconds)
	for name, want := range map[string][3]int64{"space_purpose": {54, 54, 0}, "space_classification": {3, 3, 0}, "space_classification_value": {6, 6, 0}, "space_classification_selection": {3, 3, 0}, "profile_tagset": {6, 4, 2}, "profile_tag_value": {10, 8, 2}, "space_reference": {7, 5, 2}, "user_reference": {3, 2, 1}, "organization_reference": {3, 2, 1}} {
		got := report.Counts[name]
		require.Equal(t, want, [3]int64{got.Read, got.Written, got.Skipped}, name)
	}
	require.ElementsMatch(t, tagIDs[2:], report.Counts["profile_tagset"].SkippedIDs)
	require.Equal(t, []uuid.UUID{tagIDs[0], tagIDs[0]}, report.Counts["profile_tag_value"].SkippedIDs)
	require.ElementsMatch(t, []uuid.UUID{links[5].id, links[6].id}, report.Counts["space_reference"].SkippedIDs)
	require.Equal(t, []uuid.UUID{links[9].id}, report.Counts["user_reference"].SkippedIDs)
	require.Equal(t, []uuid.UUID{links[12].id}, report.Counts["organization_reference"].SkippedIDs)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id NOT IN (SELECT id FROM entity WHERE entity_type='service_actor')`).Scan(&credentials)) // seeded rows excluded
	require.EqualValues(t, report.Counts["canonical_credential"].Written, credentials)
	_, err = f.target.Exec(t.Context(), `INSERT INTO link(owner_entity_id,role,uri) SELECT $1,id,'https://example.test/Denied' FROM attribute_type WHERE namespace='core' AND name='purpose'`, targetSpaces[0])
	require.ErrorContains(t, err, "undeclared link role")
	_, err = f.target.Exec(t.Context(), `INSERT INTO label(entity_id,value_id,actor_id) SELECT $1,id,$2 FROM choice WHERE choice_set_id=$3 LIMIT 1`, targetSpaces[0], f.users[0].ID, groups[0].id)
	require.ErrorContains(t, err, "not per-actor")
}

func TestImportAboutFacetRefusals(t *testing.T) {
	for _, bad := range []string{"unknown cardinality", "too many selections", "unknown selection", "repeated source value", "empty definition", "malformed value", "null choice label", "inapplicable tagset", "wrong tagset type", "normalized name collision"} {
		t.Run(bad, func(t *testing.T) {
			f := newImportFixture(t, "Refusal hosting user")
			group, tag := uuid.New(), uuid.New()
			_, err := f.source.Exec(t.Context(), `INSERT INTO classification_entry(id,version,"displayLabel",cardinality,"valueSet","selectedValueIDs",display,"sortOrder","spaceAboutId")
 SELECT $1,1,'Same name','single-select','[{"id":"first","label":"First"},{"id":"second","label":"Second"}]','["first"]',true,0,"aboutId" FROM space WHERE id=$2`, group, f.spaces[0])
			require.NoError(t, err)
			_, err = f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1,1,'default','freeform','Kept',a."profileId" FROM space s JOIN space_about a ON a.id=s."aboutId" WHERE s.id=$2`, tag, f.spaces[0])
			require.NoError(t, err)
			var sql string
			switch bad {
			case "unknown cardinality":
				sql = `UPDATE classification_entry SET cardinality='unknown'`
			case "too many selections":
				sql = `UPDATE classification_entry SET "selectedValueIDs"='["first","second"]'`
			case "unknown selection":
				sql = `UPDATE classification_entry SET "selectedValueIDs"='["missing"]'`
			case "repeated source value":
				sql = `UPDATE classification_entry SET "valueSet"='[{"id":"first","label":"First"},{"id":"first","label":"Second"}]'`
			case "empty definition":
				sql = `UPDATE classification_entry SET "displayLabel"='  '`
			case "malformed value":
				sql = `UPDATE classification_entry SET "valueSet"='[{"id":42,"label":"Bad typed key"}]'`
			case "null choice label":
				sql = `UPDATE classification_entry SET "valueSet"='[{"id":"first","label":null}]'`
			case "inapplicable tagset":
				sql = `UPDATE tagset SET name='skills'`
			case "wrong tagset type":
				sql = `UPDATE tagset SET type='select-one'`
			case "normalized name collision":
				sql = `INSERT INTO classification_entry(id,version,"displayLabel",cardinality,"valueSet","selectedValueIDs",display,"sortOrder","spaceAboutId") SELECT uuid_generate_v4(),version,' SAME  NAME ',cardinality,"valueSet","selectedValueIDs",display,1,"spaceAboutId" FROM classification_entry`
			}
			_, err = f.source.Exec(t.Context(), sql)
			require.NoError(t, err)
			held := f.preparationSnapshot(t)[2]
			f.bindDSNs(t)
			_, err = f.run(t)
			require.Error(t, err)
			require.NoFileExists(t, f.output)
			var users, sets, links int
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM "user"),(SELECT count(*) FROM choice_set s JOIN attribute_type t ON t.id=s.attribute_type_id WHERE t.name IN ('classification','tags')),(SELECT count(*) FROM link)`).Scan(&users, &sets, &links))
			require.Zero(t, users)
			require.Zero(t, sets)
			require.Zero(t, links)
			require.Equal(t, held, f.preparationSnapshot(t)[2])
		})
	}
}

func TestImportAboutProfileFields(t *testing.T) {
	f := newImportFixture(t, "First About user", "Second About user")
	org := f.addOrganization(t, "About organization", "about-organization", `{}`, `{"value":"notVerified"}`)
	type metadata struct {
		owner                uuid.UUID
		kind, title          string
		tagline, description *string
		location             string
		city, country        *string
		geo                  string
	}
	empty, markdown, country := "", "# Original **Markdown**\n\nLine two.", "NL"
	city := " Utrecht "
	cases := []metadata{
		{f.users[0].ID, "user", f.users[0].Title, &empty, &markdown,
			`{"addressLine1":null,"addressLine2":null,"postalCode":null,"stateOrProvince":"","city":" Utrecht ","country":"","lat":52.091,"lng":5.122}`, &city, &empty, `{"isValid":true,"latitude":52.091,"longitude":5.122}`},
		{f.users[1].ID, "user", f.users[1].Title, nil, &empty, "", nil, nil, ""},
		{org.ID, "organization", "About organization", &markdown, nil,
			`{"addressLine1":null,"addressLine2":null,"postalCode":null,"stateOrProvince":"Original province","city":null,"country":"NL"}`, nil, &country, `{"isValid":false,"latitude":100,"longitude":200}`},
		{f.spaces[0], "space", "Imported space 00", nil, &markdown,
			`{"addressLine1":null,"addressLine2":null,"postalCode":null,"stateOrProvince":"","city":"","country":null,"lat":-33.9,"lng":18.4}`, &empty, nil, `{"isValid":true,"latitude":-33.9,"longitude":18.4}`},
		{f.spaces[1], "space", "Imported space 01", &markdown, &empty, "", nil, nil, ""},
		{f.spaces[2], "space", "Imported space 02", &empty, &markdown,
			`{"addressLine1":null,"addressLine2":null,"postalCode":null,"stateOrProvince":"","city":" Utrecht ","country":"NL","lat":52.091,"lng":5.122}`, &city, &country, `{"isValid":true,"latitude":52.091,"longitude":5.122}`},
	}
	stamp := time.Date(2016, 7, 8, 9, 10, 11, 123000000, time.UTC)
	for _, c := range cases {
		var profile uuid.UUID
		require.NoError(t, f.source.QueryRow(t.Context(), `SELECT "profileId" FROM actor WHERE id=$1 AND $2<>'space'
 UNION ALL SELECT a."profileId" FROM space s JOIN space_about a ON a.id=s."aboutId" WHERE s.id=$1 AND $2='space'`, c.owner, c.kind).Scan(&profile))
		var location *uuid.UUID
		if c.location != "" {
			id := uuid.New()
			location = &id
			state := ""
			if c.kind == "organization" {
				state = "Original province"
			}
			_, err := f.source.Exec(t.Context(), `INSERT INTO location(id,version,city,country,"geoLocation","stateOrProvince") VALUES($1,1,$2,$3,$4,$5)`, id, c.city, c.country, c.geo, state)
			require.NoError(t, err)
		}
		_, err := f.source.Exec(t.Context(), `UPDATE profile SET tagline=$2,description=$3,"updatedDate"=$4,"locationId"=$5 WHERE id=$1`, profile, c.tagline, c.description, stamp, location)
		require.NoError(t, err)
	}
	var before, after string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(p)::text,',' ORDER BY id)) FROM profile p`).Scan(&before))
	f.bindDSNs(t)
	command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer with private synthetic fixture paths.
	data, err := command.CombinedOutput()
	require.NoError(t, err, string(data))
	for _, c := range cases {
		owner := c.owner
		if c.kind == "space" {
			owner = f.importedSpaceID(t, owner)
		}
		var title string
		var tagline, description *string
		var location json.RawMessage
		var updated time.Time
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT display_name,tagline,description,location,updated_at FROM profile WHERE entity_id=$1`, owner).Scan(&title, &tagline, &description, &location, &updated))
		require.Equal(t, c.title, title)
		require.Equal(t, c.tagline, tagline)
		require.Equal(t, c.description, description)
		require.True(t, stamp.Equal(updated))
		if c.location == "" {
			require.Nil(t, location)
		} else {
			require.JSONEq(t, c.location, string(location))
		}
	}
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(p)::text,',' ORDER BY id)) FROM profile p`).Scan(&after))
	require.Equal(t, before, after)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	bindings := len(f.users) + len(f.spaces) + 1
	require.EqualValues(t, bindings, report.Counts["profile"].Read)
	require.EqualValues(t, bindings, report.Counts["profile"].Written)
	require.NotContains(t, report.Counts, "location/state_or_province") // ORG02: carried, no longer dropped
	for _, name := range []string{"space_reference", "user_reference", "organization_reference"} {
		require.Contains(t, report.Counts, name)
		require.Equal(t, actors.Count{SkippedIDs: []uuid.UUID{}}, report.Counts[name])
	}
	var disabled, prefs int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O'`).Scan(&disabled))
	require.Zero(t, disabled)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(DISTINCT user_id) FROM notification_preference`).Scan(&prefs))
	require.Equal(t, 2, prefs)
}

func TestImporterNotificationPreferencesPublicCommand(t *testing.T) {
	f := newImportFixture(t, "First preference user", "Second preference user")
	orphan := uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO user_settings(id,version,communication,privacy,notification) VALUES($1,1,'{}','{}','{}')`, orphan)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE user_settings s SET notification=jsonb_set(s.notification,'{space,admin,communicationMessageReceived}',
 '{"email":false,"inApp":true,"push":false}') FROM "user" u WHERE u."settingsId"=s.id`) // legacy stores the dropped leads-message preference
	require.NoError(t, err)
	var before, after string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(s)::text,',' ORDER BY id)) FROM user_settings s`).Scan(&before))
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT md5(string_agg(to_jsonb(s)::text,',' ORDER BY id)) FROM user_settings s`).Scan(&after))
	require.Equal(t, before, after)
	// Overrides only; a row exists where the legacy choice differs from the purpose defaults, an
	// undeclared channel has no choice and is stored off.
	cells, overrides := 0, 0
	for _, u := range f.users {
		var source map[string]any
		require.NoError(t, f.source.QueryRow(t.Context(), `SELECT s.notification FROM admitted."user" u JOIN admitted.user_settings s ON s.id=u."settingsId" WHERE u.id=$1`, u.ID).Scan(&source))
		var native map[string]map[string]bool
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT COALESCE(jsonb_object_agg(t.name,jsonb_build_object('inapp',p.in_app,'email',p.email,'push',p.push)),'{}')
 FROM notification_preference p JOIN attribute_type t ON t.id=p.purpose_id WHERE p.user_id=$1`, u.ID).Scan(&native))
		effective := map[string]map[string]bool{}
		for _, entry := range f.catalog {
			leaf := source
			for _, key := range strings.Split(entry[0], ".") {
				leaf = leaf[key].(map[string]any)
			}
			require.Len(t, leaf, 3, "legacy also stores unsupported channels")
			var defaults map[string]bool
			require.NoError(t, json.Unmarshal([]byte(entry[4]), &defaults))
			purpose := strings.TrimPrefix(entry[1], "core.")
			expected, differs := map[string]bool{"inapp": false, "email": false, "push": false}, false
			for _, channel := range strings.Split(entry[3], ",") {
				expected[channel] = leaf[strings.ReplaceAll(channel, "inapp", "inApp")].(bool)
				differs = differs || expected[channel] != defaults[channel]
				cells++
			}
			stored, ok := native[purpose]
			require.Equal(t, differs, ok, purpose)
			if ok {
				require.Equal(t, expected, stored, purpose)
				overrides++
			}
			effective[purpose] = expected
		}
		require.Len(t, effective, 41)
		require.LessOrEqual(t, len(native), 41)
		require.Equal(t, effective["membership_requested"], effective["organization_message_sender"])
	}
	require.Equal(t, 234, cells)
	require.Positive(t, overrides)
	type timing struct {
		Mode       string
		Quiet, Max int
	}
	var purposes map[string]struct {
		Category            string
		Channels            []string
		Defaults            map[string]bool
		Locked              []string
		Debounce            map[string]timing
		ChannelsByActorKind map[string][]string `json:"channels_by_actor_kind"`
		SourceKinds         []string            `json:"source_kinds"`
	}
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT jsonb_object_agg(name,options) FROM attribute_type WHERE namespace='core' AND kind='notification'`).Scan(&purposes))
	require.Len(t, purposes, 50)
	for _, entry := range f.catalog {
		o := purposes[strings.TrimPrefix(entry[1], "core.")]
		require.Equal(t, entry[2], o.Category)
		require.Equal(t, strings.Split(entry[3], ","), o.Channels)
		var defaults map[string]bool
		var locked []string
		require.NoError(t, json.Unmarshal([]byte(entry[4]), &defaults))
		require.NoError(t, json.Unmarshal([]byte(entry[5]), &locked))
		require.Equal(t, defaults, o.Defaults)
		require.Equal(t, locked, o.Locked)
	}
	special := map[string]timing{
		"user_conversation_message_direct/push":      {"digest", 5, 60},
		"user_conversation_message_group/push":       {"digest", 5, 120},
		"user_conversation_message_direct/email":     {"digest", 300, 1800},
		"user_conversation_message_group/email":      {"digest", 1200, 3600},
		"space_collaboration_callout_reaction/email": {"leading", 300, 0},
	}
	for name, purpose := range purposes {
		require.Equal(t, map[string][]string{"guest": {}}, purpose.ChannelsByActorKind)
		for _, channel := range purpose.Channels {
			expected, exists := special[name+"/"+channel]
			if !exists {
				expected = timing{Mode: "immediate"}
			}
			require.Equal(t, expected, purpose.Debounce[channel])
		}
	}
	for name, event := range map[string]string{
		"signup_welcome": "identity.email_verified.v1", "password_changed": "identity.password_changed.v1",
		"second_factor_changed": "identity.second_factor_changed.v1", "template_defaults_cleared": "template.defaults_cleared.v1",
	} {
		o := purposes[name]
		require.Equal(t, "platform", o.Category)
		require.Equal(t, []string{event}, o.SourceKinds)
		require.Equal(t, o.Channels, o.Locked)
		for _, channel := range o.Channels {
			require.True(t, o.Defaults[channel])
		}
	}
	require.Equal(t, []string{"inapp", "email", "push"}, purposes["signup_welcome"].Channels)
	require.Equal(t, []string{"email"}, purposes["password_changed"].Channels)
	require.Equal(t, []string{"email"}, purposes["second_factor_changed"].Channels)
	require.Equal(t, []string{"inapp"}, purposes["template_defaults_cleared"].Channels)
	for _, removed := range []string{"event_upcoming", "task_assigned", "vc_ingest_finished"} {
		require.NotContains(t, purposes, removed)
	}
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Equal(t, actors.Count{Read: 2, Written: 2}, report.Counts["notification_prefs"])
	dropped := report.Counts["notification_prefs/space_lead_message_dropped"]
	require.EqualValues(t, 2, dropped.Read)
	require.EqualValues(t, 2, dropped.Skipped)
	require.ElementsMatch(t, []uuid.UUID{f.users[0].ID, f.users[1].ID}, dropped.SkippedIDs)
	require.Equal(t, int64(3), report.Counts["source_census/user_settings"].Read)
	require.Equal(t, int64(1), report.Counts["source_census/user_settings"].Skipped)
	require.Equal(t, []uuid.UUID{orphan}, report.Counts["source_census/user_settings"].SkippedIDs)
}

func TestImporterMissingAccountAdmissionPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Missing account user", "Valid account user")
	bad := f.users[0]
	_, err := f.source.Exec(t.Context(), `DELETE FROM account WHERE id=$1`, bad.AccountID)
	require.NoError(t, err)
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	var present bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM "user" WHERE id=$1)`, bad.ID).Scan(&present))
	require.False(t, present)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM "user" WHERE id=$1)`, f.users[1].ID).Scan(&present))
	require.True(t, present)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct {
		Counts map[string]struct {
			Read, Written, Skipped int64
			SkippedIDs             []uuid.UUID
		}
	}
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 2, report.Counts["source_census/user"].Read)
	require.EqualValues(t, 1, report.Counts["user"].Written)
	require.EqualValues(t, 1, report.Counts["source_census/user"].Skipped)
	require.Contains(t, report.Counts["source_census/user"].SkippedIDs, bad.ID)
}

func TestImporterOrganizationsPublicCommand(t *testing.T) {
	base := strings.Repeat("界", 128)
	f := newImportFixture(t, base+"extended", "Second selected user", "Third selected user", "Fourth selected user")
	f.addLicenseCatalogue(t)
	ownerless := f.addOrganization(t, base, "settings", `{"membership":{"allowUsersMatchingDomainToJoin":false,"allowApplications":true},"privacy":{"contributionRolesPubliclyVisible":false}}`, `{"value":"manuallyVerified"}`)
	owned := f.addOrganization(t, "Selected organization", "fixture-organization", `{}`, `{"value":"notVerified"}`)
	_, err := f.source.Exec(t.Context(), `UPDATE organization SET "contactEmail"='org@example.test' WHERE id=$1`, owned.ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE profile SET tagline=NULL,description=NULL WHERE id=(SELECT "profileId" FROM actor WHERE id=$1)`, owned.ID)
	require.NoError(t, err)
	orphan := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO organization_verification(id,version,"organizationID") VALUES($1,1,$2::uuid::text)`, orphan, uuid.New())
	require.NoError(t, err)
	keeper, tied, newer := uuid.UUID{15: 32}, uuid.UUID{15: 48}, uuid.UUID{15: 16}
	for _, grant := range []struct {
		id      uuid.UUID
		created string
	}{{keeper, "2000-01-01"}, {tied, "2000-01-01"}, {newer, "2020-01-01"}} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId",issuer,expires,"createdDate")
 VALUES($1,1,'organization-owner',$2::uuid::text,$3,$3,'2035-01-02',$4::timestamptz)`, grant.id, owned.ID, f.users[0].ID, grant.created)
		require.NoError(t, err)
	}
	for _, grant := range []struct {
		holder, resource uuid.UUID
		kind             string
	}{{f.users[1].ID, owned.ID, "organization-owner"}, {f.users[2].ID, owned.ID, "organization-owner"}, {f.users[3].ID, owned.ID, "organization-owner"},
		{f.users[0].ID, owned.ID, "organization-admin"}, {f.users[0].ID, owned.ID, "organization-associate"},
		{f.users[0].ID, ownerless.AccountID, "account-admin"}, {f.users[1].ID, owned.AccountID, "account-admin"}} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,$2,$3::uuid::text,$4)`, uuid.New(), grant.kind, grant.resource, grant.holder)
		require.NoError(t, err)
	}
	for i, kind := range []string{"feature-beta-tester", "feature-vc-campaign"} {
		org := []importOrganization{ownerless, owned}[i]
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,$2,'',$3)`, uuid.New(), kind, org.ID)
		require.NoError(t, err)
	}
	plan := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,'account-license-plus',$2::uuid::text,$3)`, plan, ownerless.AccountID, ownerless.AccountID)
	require.NoError(t, err)
	userAccountPlan := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,'space-feature-virtual-contributors',$2::uuid::text,$2)`, userAccountPlan, f.users[0].AccountID)
	require.NoError(t, err)
	vc, persona, kb, laterGrant := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO actor(id,version,type,"nameID") VALUES($1,1,'virtual-contributor','future-contributor')`, vc)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO ai_persona(id,version,engine,prompt) VALUES($1,1,'generic-openai','[]')`, persona)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO knowledge_base(id,version) VALUES($1,1)`, kb)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO virtual_contributor(id,"rowId",settings,"platformSettings","aiPersonaID","listedInStore","searchVisibility","dataAccessMode","interactionModes","bodyOfKnowledgeType","accountId","knowledgeBaseId")
 VALUES($1,1,'{}','{}',$2,false,'account','read','[]','none',$3,$4)`, vc, persona, owned.AccountID, kb)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,'account-admin',$2::uuid::text,$3)`, laterGrant, owned.AccountID, vc)
	require.NoError(t, err)
	for _, org := range []importOrganization{ownerless, owned} {
		_, err = f.source.Exec(t.Context(), `UPDATE actor SET "updatedDate"=CASE WHEN id=$1 THEN '2013-04-05T06:07:08Z'::timestamptz ELSE '2011-03-04T05:06:07Z' END WHERE id IN ($1,$2)`, org.ID, org.AccountID)
		require.NoError(t, err)
	}
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	require.NoError(t, migrations.Check(t.Context(), f.target))
	for _, org := range []importOrganization{ownerless, owned} {
		var updated, accountUpdated time.Time
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT updated_at FROM entity WHERE id=$1),(SELECT updated_at FROM entity WHERE id=$2)`, org.ID, org.AccountID).Scan(&updated, &accountUpdated))
		require.Equal(t, time.Date(2013, 4, 5, 6, 7, 8, 0, time.UTC), updated.UTC())
		require.Equal(t, time.Date(2011, 3, 4, 5, 6, 7, 0, time.UTC), accountUpdated.UTC())
		var parent, host, creator uuid.UUID
		var created, accountCreated time.Time
		var legal, domain, website, status, verification string
		var requested, verified *time.Time
		var verifier *uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,a.parent_id,e.created_at,a.created_at,e.created_by,
 o.legal_name,o.domain,o.website,o.status,o.verification_state,o.verification_requested_at,o.verified_at,o.verified_by
 FROM organization o JOIN entity e ON e.id=o.id JOIN entity a ON a.id=$2 WHERE o.id=$1`, org.ID, org.AccountID).
			Scan(&parent, &host, &created, &accountCreated, &creator, &legal, &domain, &website, &status, &verification, &requested, &verified, &verifier))
		var platform, expectedCreator uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT platform_id(),entity_id FROM entity_marker WHERE name='legacy-unrecorded-creator'`).Scan(&platform, &expectedCreator))
		require.Equal(t, platform, parent)
		require.Equal(t, org.ID, host)
		require.Equal(t, expectedCreator, creator)
		require.Equal(t, time.Date(2012, 3, 4, 5, 6, 7, 0, time.UTC), created.UTC())
		require.Equal(t, time.Date(2010, 2, 3, 4, 5, 6, 0, time.UTC), accountCreated.UTC())
		require.Equal(t, []string{" Exact legal name ", "Duplicate.Example", "https://example.test/Exact", "active"}, []string{legal, domain, website, status})
		require.Nil(t, requested)
		require.Nil(t, verified)
		if org == ownerless {
			require.Equal(t, "manually_verified", verification) // declared organization:verification state
			var expected uuid.UUID
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-verifier'`).Scan(&expected))
			require.Equal(t, expected, *verifier)
		} else {
			require.Equal(t, "not_verified", verification)
			require.Nil(t, verifier)
		}
		var accountProfile, badHost bool
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM profile WHERE entity_id=$2),
 NOT EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='owner' AND expires_at IS NULL AND granted_via IS NULL)`, org.ID, org.AccountID).Scan(&accountProfile, &badHost))
		require.False(t, accountProfile)
		require.False(t, badHost)
	}
	var settings map[string]any
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id WHERE entity_id=$1 AND namespace='core' AND name='org_settings'`, ownerless.ID).Scan(&settings))
	require.Equal(t, map[string]any{"contribution_roles_publicly_visible": false}, settings)
	var stored bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity_attribute a JOIN attribute_type t
 ON t.id=a.attribute_type_id WHERE entity_id=$1 AND (t.namespace,t.name)=('core','org_settings'))`, owned.ID).Scan(&stored))
	require.False(t, stored)
	var email, tagline, description *string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT contact_email,tagline,description FROM organization o JOIN profile p ON p.entity_id=o.id WHERE o.id=$1`, ownerless.ID).Scan(&email, &tagline, &description))
	require.Nil(t, email)
	require.Equal(t, "Exact tagline", *tagline)
	require.Equal(t, "Exact description", *description)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT contact_email,tagline,description FROM organization o JOIN profile p ON p.entity_id=o.id WHERE o.id=$1`, owned.ID).Scan(&email, &tagline, &description))
	require.Equal(t, "org@example.test", *email)
	require.Nil(t, tagline)
	require.Nil(t, description)
	var n int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE resource_id=$1 AND role::text='owner'`, ownerless.ID).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE resource_id=$1 AND role::text='owner'`, owned.ID).Scan(&n))
	require.Equal(t, 4, n)
	var kept, issuer uuid.UUID
	var stamp, expiry time.Time
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT id,issued_by,created_at,expires_at FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='owner'`, f.users[0].ID, owned.ID).Scan(&kept, &issuer, &stamp, &expiry))
	require.Equal(t, keeper, kept)
	require.Equal(t, f.users[0].ID, issuer)
	require.Equal(t, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), stamp.UTC())
	require.Equal(t, time.Date(2035, 1, 2, 0, 0, 0, 0, time.UTC), expiry.UTC())
	var userTitle, orgTitle, handle, candidate string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT display_name FROM profile WHERE entity_id=$1`, f.users[0].ID).Scan(&userTitle))
	require.Equal(t, strings.Repeat("界", 126)+"#1", userTitle)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT display_name,e.handle,handle_candidate('settings',1) FROM profile p JOIN entity e ON e.id=p.entity_id WHERE e.id=$1`, ownerless.ID).Scan(&orgTitle, &handle, &candidate))
	require.Equal(t, base, orgTitle)
	require.Equal(t, candidate, handle)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM plan_assignment WHERE target_entity_id IN(SELECT id FROM account)`).Scan(&n))
	require.Equal(t, 7, n)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM storage_bucket WHERE entity_id IN(SELECT id FROM entity WHERE entity_type IN('user','organization','account'))`).Scan(&n))
	require.Equal(t, 12, n)
	// The seeded service-actor credentials are not the importer's; count only imported ones.
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id NOT IN (SELECT id FROM entity WHERE entity_type='service_actor')`).Scan(&n))
	require.Equal(t, 24, n)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE id IN($1,$2,$3)`, plan, laterGrant, userAccountPlan).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT count(*) FROM admitted.credential WHERE id IN($1,$2,$3)`, plan, laterGrant, userAccountPlan).Scan(&n))
	require.Equal(t, 3, n)
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 2, report.Counts["organization"].Written)
	require.EqualValues(t, 6, report.Counts["account"].Written)
	require.EqualValues(t, 3, report.Counts["organization_verification"].Read)
	require.EqualValues(t, 2, report.Counts["organization_verification"].Written)
	require.Equal(t, []uuid.UUID{orphan}, report.Counts["organization_verification"].SkippedIDs)
	require.EqualValues(t, 6, report.Counts["credential/organization-owner"].Read)
	require.EqualValues(t, 4, report.Counts["credential/organization-owner"].Written)
	require.ElementsMatch(t, []uuid.UUID{tied, newer}, report.Counts["credential/organization-owner"].AlteredIDs)
	require.Contains(t, report.Counts["credential/account-admin"].SkippedIDs, laterGrant)
	require.Equal(t, []uuid.UUID{plan}, report.Counts["credential/account-license-plus"].SkippedIDs)
	require.NotContains(t, report.Counts, "credential/space-feature-virtual-contributors")
	require.Contains(t, report.Counts["title"].AlteredIDs, f.users[0].ID)
	require.Contains(t, report.Counts["handle/served_url"].AlteredIDs, ownerless.ID)
	require.EqualValues(t, 24, report.Counts["canonical_credential"].Written)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O'`).Scan(&n))
	require.Zero(t, n)
}

func TestImporterHostedRootsPublicCommand(t *testing.T) {
	base := strings.Repeat("R", 128)
	f := newImportFixture(t, base+" extended", "Second root host")
	f.addLicenseCatalogue(t)
	org := f.addOrganization(t, "Organization root host", "root-host", `{}`, `{"value":"notVerified"}`)
	roots := []struct {
		id, account             uuid.UUID
		status, privacy, policy string
	}{{f.spaces[0], f.users[0].AccountID, "active", "private", "closed"}, {f.spaces[3], org.AccountID, "archived", "public", "inherit"},
		{f.spaces[8], f.users[1].AccountID, "demo", "private", "closed"}, {f.spaces[9], org.AccountID, "inactive", "public", "inherit"}}
	for _, root := range roots {
		_, err := f.source.Exec(t.Context(), `UPDATE space SET "accountId"=$2,visibility=$3,
 settings=jsonb_set(settings,'{privacy,mode}',to_jsonb($4::text)) WHERE id=$1`, root.id, root.account, root.status, root.privacy)
		require.NoError(t, err)
		_, err = f.source.Exec(t.Context(), `UPDATE actor SET "updatedDate"='2018-04-05T06:07:08Z' WHERE id=$1`, root.id)
		require.NoError(t, err)
	}
	_, err := f.source.Exec(t.Context(), `UPDATE space SET level=0,"parentSpaceId"=NULL,"levelZeroSpaceID"=NULL WHERE id=ANY($1::uuid[])`, []uuid.UUID{f.spaces[8], f.spaces[9]})
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE profile SET "displayName"=$2 WHERE id=(SELECT a."profileId" FROM space s JOIN space_about a ON a.id=s."aboutId" WHERE s.id=$1)`, roots[0].id, base)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE space SET "sortOrder"=17 WHERE id=$1`, roots[0].id)
	require.NoError(t, err)
	for i, kind := range []string{"space-admin", "space-member", "space-lead", "space-invitee"} {
		holder := f.users[0].ID
		if i == 1 {
			holder = org.ID
		}
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId",issuer,expires,"createdDate")
 VALUES($1,1,$2,$3::uuid::text,$4,$5,'2030-01-02T03:04:05','2014-05-06T07:08:09Z')`, uuid.New(), kind, roots[i].id, holder, f.users[1].ID)
		require.NoError(t, err)
	}
	unqualified, free, feature := uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES
 ($1,1,'space-subspace-admin',$2::uuid::text,$3),($4,1,'space-license-free','',$2),($5,1,'space-feature-memo-signing','',$2)`,
		unqualified, roots[0].id, f.users[0].ID, free, feature)
	require.NoError(t, err)
	vc, persona, kb, unavailable := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO actor(id,version,type,"nameID") VALUES($1,1,'virtual-contributor','root-future-contributor')`, vc)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO ai_persona(id,version,engine,prompt) VALUES($1,1,'generic-openai','[]')`, persona)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO knowledge_base(id,version) VALUES($1,1)`, kb)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO virtual_contributor(id,"rowId",settings,"platformSettings","aiPersonaID","listedInStore","searchVisibility","dataAccessMode","interactionModes","bodyOfKnowledgeType","accountId","knowledgeBaseId")
 VALUES($1,1,'{}','{}',$2,false,'account','read','[]','none',$3,$4)`, vc, persona, org.AccountID, kb)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,'space-member',$2::uuid::text,$3)`, unavailable, roots[0].id, vc)
	require.NoError(t, err)
	before := f.preparationSnapshot(t)
	var otherRoleFields, otherSpaceFields string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT
 (SELECT md5(string_agg(((to_jsonb(r)-'credential')||jsonb_build_object('credential',credential-'resourceID'))::text,E'\n' ORDER BY id)) FROM role r),
 (SELECT md5(string_agg((to_jsonb(s)-'parentSpaceId')::text,E'\n' ORDER BY id)) FROM space s)`).Scan(&otherRoleFields, &otherSpaceFields))
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	after := f.preparationSnapshot(t)
	require.NotEqual(t, before[0], after[0])
	require.NotEqual(t, before[1], after[1])
	require.Equal(t, before[2], after[2], "every raw Held row remains unchanged")
	var preserved, preservedSpace string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT
 (SELECT md5(string_agg(((to_jsonb(r)-'credential')||jsonb_build_object('credential',credential-'resourceID'))::text,E'\n' ORDER BY id)) FROM role r),
 (SELECT md5(string_agg((to_jsonb(s)-'parentSpaceId')::text,E'\n' ORDER BY id)) FROM space s)`).Scan(&preserved, &preservedSpace))
	require.Equal(t, otherRoleFields, preserved)
	require.Equal(t, otherSpaceFields, preservedSpace)
	var wrongScopes int
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT count(*) FROM role r JOIN community c ON c."roleSetId"=r."roleSetId" JOIN space s ON s."communityId"=c.id WHERE r.credential->>'resourceID' IS DISTINCT FROM s.id::text`).Scan(&wrongScopes))
	require.Zero(t, wrongScopes)
	for _, index := range []int{3, 4, 5, 6, 7} {
		var parent *uuid.UUID
		require.NoError(t, f.source.QueryRow(t.Context(), `SELECT "parentSpaceId" FROM space WHERE id=$1`, f.spaces[index]).Scan(&parent))
		switch index {
		case 3:
			require.Nil(t, parent)
		case 4, 5:
			require.Equal(t, &f.spaces[3], parent)
		default:
			require.Equal(t, &f.spaces[1], parent)
		}
	}
	mappedRoots := make([]uuid.UUID, len(roots))
	for i, root := range roots {
		mappedRoots[i] = f.importedSpaceID(t, root.id)
		var parent, account, host, room, sourceRoom uuid.UUID
		var created, entityUpdated, updated time.Time
		var title, handle string
		var tagline *string
		var description string
		var pinned bool
		var rawSettings []byte
		var facts map[string]any
		var fileLimit int64
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,s.account_id,(SELECT target_entity_id FROM entity_reference WHERE owner_entity_id=s.id AND role='host'),
 e.created_at,e.updated_at,p.updated_at,p.display_name,e.handle,p.tagline,p.description,s.pinned,s.settings,
 (SELECT jsonb_object_agg(fact_id,COALESCE(to_jsonb((value).boolean_value),to_jsonb((value).string_value))) FROM entity_fact WHERE entity_id=s.id AND entity_type='space'),
 b.max_file_size FROM space s JOIN entity e ON e.id=s.id JOIN profile p ON p.entity_id=s.id
 JOIN storage_bucket b ON b.entity_id=s.id WHERE s.id=$1`, mappedRoots[i]).
			Scan(&parent, &account, &host, &created, &entityUpdated, &updated, &title, &handle, &tagline, &description, &pinned, &rawSettings, &facts, &fileLimit))
		var platform uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT platform_id()`).Scan(&platform))
		require.Equal(t, platform, parent)
		require.Equal(t, root.account, account)
		require.Equal(t, root.account, host)
		// Status (top-level), parent rights policy and switches are entity_fact values.
		require.Equal(t, map[string]any{"visibility": root.status, "parent_rights_policy": root.policy, "membership_policy": "open",
			"allow_subspaces": false, "allow_callouts": true, "inherit_membership": false, "allow_platform_support_as_admin": false,
			"subspace_invites": false, "allow_guests": false, "promote": false}, facts) // the promote fact's type default
		require.Equal(t, time.Date(2011, 2, 3, 4, 5, 6, 0, time.UTC), created.UTC())
		require.Equal(t, time.Date(2018, 4, 5, 6, 7, 8, 0, time.UTC), entityUpdated.UTC())
		require.Equal(t, time.Date(2017, 3, 4, 5, 6, 7, 0, time.UTC), updated.UTC())
		require.Nil(t, tagline)
		require.Equal(t, "Exact root description", description)
		require.False(t, pinned)
		require.EqualValues(t, 15728640, fileLimit)
		var expectedTitle, expectedHandle string
		require.NoError(t, f.source.QueryRow(t.Context(), `SELECT p."displayName",a."nameID",s."storageAggregatorId" FROM space s JOIN actor a ON a.id=s.id JOIN space_about sa ON sa.id=s."aboutId" JOIN profile p ON p.id=sa."profileId" WHERE s.id=$1`, root.id).Scan(&expectedTitle, &expectedHandle, &sourceRoom))
		require.Equal(t, expectedTitle, title)
		require.Equal(t, expectedHandle, handle)
		var settings struct {
			SortMode                  string    `json:"sort_mode"`
			VideoCallRoomID           uuid.UUID `json:"video_call_room_id"`
			EventsFromSubspaces       bool      `json:"events_from_subspaces"`
			UserInformationVisibility *string   `json:"user_information_visibility"`
			Permissions               struct {
				MembersVideoCall bool `json:"members_video_call"`
			} `json:"permissions"`
		}
		decoder := json.NewDecoder(bytes.NewReader(rawSettings))
		decoder.DisallowUnknownFields()
		require.NoError(t, decoder.Decode(&settings))
		room = settings.VideoCallRoomID
		require.Equal(t, sourceRoom, room)
		require.Equal(t, "alphabetical", settings.SortMode)
		require.Nil(t, settings.UserInformationVisibility)
		require.False(t, settings.EventsFromSubspaces)
		require.True(t, settings.Permissions.MembersVideoCall)
	}
	var userTitle string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT display_name FROM profile WHERE entity_id=$1`, f.users[0].ID).Scan(&userTitle))
	require.Equal(t, strings.Repeat("R", 126)+"#1", userTitle)
	var sortOrder int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT sort_order FROM space WHERE id=$1`, mappedRoots[0]).Scan(&sortOrder))
	require.Equal(t, 17, sortOrder)
	var grants, owners, disabled int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER(WHERE role::text='owner') FROM credential WHERE resource_id=ANY($1::uuid[])`, mappedRoots).Scan(&grants, &owners))
	require.Equal(t, 4, grants, "three held roles plus the subspace admin's inviter on the root (MEM01)")
	require.Zero(t, owners)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O'`).Scan(&disabled))
	require.Zero(t, disabled)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, len(f.spaces), report.Counts["SPC01"].Read)
	require.EqualValues(t, len(f.spaces), report.Counts["SPC01"].Written)
	require.ElementsMatch(t, f.spaces[3:8], report.Counts["space"].AlteredIDs)
	require.Subset(t, report.Counts["handle/served_url"].AlteredIDs, f.spaces[6:8])
	require.EqualValues(t, 162, report.Counts["role"].Written)
	require.Len(t, report.Counts["role"].AlteredIDs, 162)
	require.Contains(t, report.Counts["title"].AlteredIDs, roots[0].id)
	require.NotContains(t, report.Counts["credential/space-subspace-admin"].SkippedIDs, unqualified, "MEM01: carried as inviter")
	require.EqualValues(t, 1, report.Counts["credential/space-subspace-admin"].Written)
	require.EqualValues(t, 1, report.Counts["credential/space-invitee"].Skipped)
	require.EqualValues(t, 1, report.Counts["MEM01"].Refusals["no_open_invitation"].Count)
	require.Contains(t, report.Counts["credential/space-member"].SkippedIDs, unavailable)
	require.Equal(t, []uuid.UUID{free}, report.Counts["credential/space-license-free"].SkippedIDs)
	require.Equal(t, []uuid.UUID{feature}, report.Counts["credential/space-feature-memo-signing"].SkippedIDs)
}

func TestImporterDescendantsAndAncestorMembersPublicCommand(t *testing.T) {
	f := newImportFixture(t, "First descendant member", "Existing parent member")
	org := f.addOrganization(t, "Descendant organization member", "descendant-member", `{}`, `{"value":"notVerified"}`)
	keeper, surplus := uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId",issuer,"createdDate") VALUES
 ($1,1,'space-member',$3::uuid::text,$4,$5,'2014-05-06T07:08:09Z'),
 ($2,1,'space-member',$3::uuid::text,$4,$4,'2015-05-06T07:08:09Z')`, keeper, surplus, f.spaces[6], f.users[0].ID, f.users[1].ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE actor SET "nameID"='shared-sub' WHERE id=ANY($1::uuid[])`, []uuid.UUID{f.spaces[2], f.spaces[4]})
	require.NoError(t, err)
	for _, grant := range []struct {
		holder, resource uuid.UUID
		kind             string
	}{{f.users[0].ID, f.spaces[7], "space-member"}, {f.users[0].ID, f.spaces[1], "space-lead"},
		{f.users[1].ID, f.spaces[4], "space-member"}, {f.users[1].ID, f.spaces[3], "space-member"},
		{org.ID, f.spaces[2], "space-member"}, {f.users[0].ID, f.spaces[6], "space-subspace-admin"}} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,$2,$3::uuid::text,$4)`, uuid.New(), grant.kind, grant.resource, grant.holder)
		require.NoError(t, err)
	}
	before := f.preparationSnapshot(t)
	f.bindDSNs(t)
	started := time.Now().UTC()
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	finished := time.Now().UTC()
	after := f.preparationSnapshot(t)
	require.Equal(t, before[2], after[2], "raw Held rows stay unchanged")
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	added := report.Counts["credential/import_created_ancestor_member"]
	require.Zero(t, added.Read)
	require.EqualValues(t, 4, added.Written)
	require.Len(t, added.AlteredIDs, 4)
	require.EqualValues(t, 6, report.Counts["credential/space-member"].Read)
	require.EqualValues(t, 5, report.Counts["credential/space-member"].Written)
	require.Equal(t, []uuid.UUID{surplus}, report.Counts["credential/space-member"].AlteredIDs)
	require.EqualValues(t, 1, report.Counts["credential/space-subspace-admin"].Written, "MEM01: inviter on the parent space")
	actual := map[[2]uuid.UUID]bool{}
	for _, id := range added.AlteredIDs {
		require.EqualValues(t, 7, id.Version())
		var holder, resource uuid.UUID
		var role, marker string
		var expiry *time.Time
		var created time.Time
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT c.actor_id,c.resource_id,c.role::text,m.name,c.expires_at,c.created_at
 FROM credential c JOIN entity_marker m ON m.entity_id=c.issued_by WHERE c.id=$1`, id).Scan(&holder, &resource, &role, &marker, &expiry, &created))
		require.Equal(t, "member", role)
		require.Equal(t, "legacy-unrecorded-issuer", marker)
		require.Nil(t, expiry)
		require.False(t, created.Before(started))
		require.False(t, created.After(finished))
		actual[[2]uuid.UUID{holder, resource}] = true
	}
	require.Equal(t, map[[2]uuid.UUID]bool{
		{f.users[0].ID, f.importedSpaceID(t, f.spaces[1])}: true, {f.users[0].ID, f.importedSpaceID(t, f.spaces[0])}: true,
		{org.ID, f.importedSpaceID(t, f.spaces[1])}: true, {org.ID, f.importedSpaceID(t, f.spaces[0])}: true,
	}, actual)
	var keptID, keptIssuer uuid.UUID
	var keptAt time.Time
	var keptExpiry *time.Time
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT id,issued_by,expires_at,created_at FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`, f.users[0].ID, f.importedSpaceID(t, f.spaces[6])).Scan(&keptID, &keptIssuer, &keptExpiry, &keptAt))
	require.Equal(t, keeper, keptID)
	require.Equal(t, f.users[1].ID, keptIssuer)
	require.Nil(t, keptExpiry)
	require.Equal(t, time.Date(2014, 5, 6, 7, 8, 9, 0, time.UTC), keptAt.UTC())
	for _, id := range f.spaces {
		targetID := f.importedSpaceID(t, id)
		var sourceHandle, handle string
		require.NoError(t, f.source.QueryRow(t.Context(), `SELECT "nameID" FROM actor WHERE id=$1`, id).Scan(&sourceHandle))
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, targetID).Scan(&handle))
		require.Equal(t, sourceHandle, handle)
		var sourceParent, sourceAccount *uuid.UUID
		var sourceRoot uuid.UUID
		var sourceDepth int
		require.NoError(t, f.source.QueryRow(t.Context(), `SELECT "parentSpaceId",CASE WHEN "parentSpaceId" IS NULL THEN "accountId" END,
 CASE WHEN "parentSpaceId" IS NULL THEN id ELSE "levelZeroSpaceID" END,level FROM space WHERE id=$1`, id).Scan(&sourceParent, &sourceAccount, &sourceRoot, &sourceDepth))
		var parent, root uuid.UUID
		var account *uuid.UUID
		var depth int
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,s.account_id,
 (SELECT max(depth) FROM entity_ancestors(s.id) WHERE entity_type='space'),
 (SELECT id FROM entity_ancestors(s.id) WHERE entity_type='space' ORDER BY depth DESC LIMIT 1)
 FROM space s JOIN entity e ON e.id=s.id WHERE s.id=$1`, targetID).Scan(&parent, &account, &depth, &root))
		var expectedParent uuid.UUID
		if sourceParent == nil {
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT platform_id()`).Scan(&expectedParent))
		} else {
			expectedParent = f.importedSpaceID(t, *sourceParent)
		}
		require.Equal(t, expectedParent, parent)
		require.Equal(t, sourceAccount, account)
		require.Equal(t, f.importedSpaceID(t, sourceRoot), root)
		require.Equal(t, sourceDepth, depth)
	}
	var credentialCount, disabled int64
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential c JOIN entity a ON a.id=c.actor_id WHERE a.entity_type IN('user','organization','space')`).Scan(&credentialCount))
	require.Equal(t, credentialCount, report.Counts["canonical_credential"].Written)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O'`).Scan(&disabled))
	require.Zero(t, disabled)
	require.EqualValues(t, len(f.spaces), report.Counts["SPC01"].Written)
}

func TestImporterSubspaceSidebarPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Sidebar owner")
	flows := make(map[int]uuid.UUID)
	for _, i := range []int{0, 1, 2, 3, 4, 5, 6} {
		collaboration, flow := uuid.New(), uuid.New()
		flows[i] = flow
		_, err := f.source.Exec(t.Context(), `INSERT INTO innovation_flow(id,version,settings) VALUES($1,1,'{}');
 INSERT INTO collaboration(id,version,"innovationFlowId") VALUES($2,1,$1);
 UPDATE space SET "collaborationId"=$2 WHERE id=$3`, pgx.QueryExecModeSimpleProtocol, flow, collaboration, f.spaces[i])
		require.NoError(t, err)
	}
	orphanFlow := uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO innovation_flow(id,version,settings) VALUES($1,1,'{}')`, orphanFlow)
	require.NoError(t, err)
	for _, state := range []struct {
		owner, order int
		id, settings string
	}{
		{0, 0, "00000000-0000-0000-0000-000000000010", `{"sidebar":["intent"]}`},
		{1, 0, "00000000-0000-0000-0000-000000000011", `{"sidebar":["activity"]}`},
		{1, -5, "00000000-0000-0000-0000-000000000021", `{"sidebar":["index"]}`},
		{1, -5, "00000000-0000-0000-0000-000000000020", `{"visible":false,"sidebar":["events","about","intent"]}`},
		{2, 0, "00000000-0000-0000-0000-000000000022", `{"sidebar":["community","search"]}`},
		{3, 0, "00000000-0000-0000-0000-000000000023", `{"sidebar":["guidelines"]}`},
		{4, 0, "00000000-0000-0000-0000-000000000024", `{"sidebar":[]}`},
		{4, 5, "00000000-0000-0000-0000-000000000025", `{"sidebar":["activity"]}`},
		{5, 0, "00000000-0000-0000-0000-000000000026", `{}`},
		{5, 5, "00000000-0000-0000-0000-000000000027", `{"sidebar":["activity"]}`},
	} {
		_, err = f.source.Exec(t.Context(), `INSERT INTO innovation_flow_state(id,version,"displayName",settings,"sortOrder","innovationFlowId")
 VALUES($1::uuid,1,'Fixture state '||$1::uuid::text,$2,$3,$4)`, uuid.MustParse(state.id), state.settings, state.order, flows[state.owner])
		require.NoError(t, err)
	}
	_, err = f.source.Exec(t.Context(), `UPDATE innovation_flow SET "currentStateID"=$1 WHERE id=$2`,
		uuid.MustParse("00000000-0000-0000-0000-000000000011"), flows[1])
	require.NoError(t, err)
	orphan := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO innovation_flow_state(id,version,"displayName",settings,"sortOrder","innovationFlowId")
 VALUES($1,1,'Orphan state','{"sidebar":["createPost"]}',-100,$2)`, orphan, orphanFlow)
	require.NoError(t, err)
	const snapshot = `SELECT
 (SELECT md5(string_agg(to_jsonb(c)::text,E'\n' ORDER BY id)) FROM collaboration c),
 (SELECT md5(string_agg(to_jsonb(f)::text,E'\n' ORDER BY id)) FROM innovation_flow f),
 (SELECT md5(string_agg(to_jsonb(s)::text,E'\n' ORDER BY id)) FROM innovation_flow_state s)`
	var before, after [3]string
	require.NoError(t, f.source.QueryRow(t.Context(), snapshot).Scan(&before[0], &before[1], &before[2]))
	f.bindDSNs(t)
	cmd := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private synthetic fixture paths.
	data, err := cmd.CombinedOutput()
	require.NoError(t, err, string(data))
	require.NoError(t, f.source.QueryRow(t.Context(), snapshot).Scan(&after[0], &after[1], &after[2]))
	require.Equal(t, before, after)
	var schema []byte
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT value_schema FROM attribute_type WHERE namespace='core' AND name='space_settings'`).Scan(&schema))
	schemas, err := kind.CompileSchemas(map[string][]byte{"core/space_settings": schema})
	require.NoError(t, err)
	expected := map[int]string{1: `["events","about","intent"]`, 2: `["community","search"]`, 4: `[]`}
	for i, id := range f.spaces {
		var settings []byte
		var room, sourceRoom uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT settings,(settings->>'video_call_room_id')::uuid FROM space WHERE id=$1`, f.importedSpaceID(t, id)).Scan(&settings, &room))
		require.NoError(t, f.source.QueryRow(t.Context(), `SELECT "storageAggregatorId" FROM space WHERE id=$1`, id).Scan(&sourceRoom))
		require.Equal(t, sourceRoom, room)
		require.NoError(t, schemas.Validate("core", "space_settings", settings))
		var values map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(settings, &values))
		if sidebar, ok := expected[i]; ok {
			require.JSONEq(t, sidebar, string(values["subspace_sidebar"]))
		} else {
			require.NotContains(t, values, "subspace_sidebar")
		}
	}
	var orphaned, stages, disabled int
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT count(*) FROM admitted.innovation_flow_state WHERE id=$1`, orphan).Scan(&orphaned))
	require.Zero(t, orphaned)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
 JOIN attribute_type t ON t.id=s.attribute_type_id WHERE t.namespace='core' AND t.name='stage'`).Scan(&stages))
	require.Equal(t, 10, stages)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled<>'O'`).Scan(&disabled))
	require.Zero(t, disabled)
}

func TestImporterHistoricalAuditPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Audit subject", "Original administrator")
	requests := f.addMembershipHistory(t)
	requestCreator, missing, missingSubject := *requests[len(requests)-1].Creator, uuid.New(), uuid.New()
	type historical struct {
		id, subject            uuid.UUID
		initiator, correlation *uuid.UUID
		sourceOutcome, outcome string
		created                time.Time
	}
	var expected []historical
	const details = `{"oldEmail":"old-audit@example.test","newEmail":"new-audit@example.test","reason":"Original 日本語 reason","approver":{"name":"Original approver","role":"Original role"}}`
	const payload = `{"old_email":"old-audit@example.test","new_email":"new-audit@example.test","reason":"Original 日本語 reason","approver":{"name":"Original approver","role":"Original role"}}`
	add := func(id, subject uuid.UUID, initiator *uuid.UUID, sourceOutcome, outcome string, sourceCorrelation, correlation *uuid.UUID, failure *string) {
		created := time.Date(2010, 2, 3, 4, 5, len(expected), 123456000, time.FixedZone("source", 20700))
		_, err := f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry(id,"rowId","createdDate","updatedDate",version,category,"subjectUserId","initiatorUserId","initiatorRole",outcome,"failureReason","correlationId",details)
 VALUES($1,$2,$3,$4,7,'email_change',$5,$6,'platform_admin',$7,$8,$9,$10)`, id, len(expected)+1, created, created.Add(72*time.Hour), subject, initiator, sourceOutcome, failure, sourceCorrelation, details)
		require.NoError(t, err)
		expected = append(expected, historical{id, subject, initiator, correlation, sourceOutcome, outcome, created})
	}
	for i := range 12 {
		start, completed, sourceCorrelation := uuid.New(), uuid.New(), uuid.New()
		initiators := []*uuid.UUID{&missing, &requestCreator, &f.users[1].ID, nil}
		subject := f.users[0].ID
		if i == 10 {
			subject = missingSubject
		}
		add(start, subject, initiators[i%4], "commit_started", "requested", &sourceCorrelation, &start, nil)
		add(completed, subject, initiators[i%4], "committed", "completed", &sourceCorrelation, &start, nil)
	}
	failures := map[uuid.UUID]string{}
	for i, reason := range []string{"no_change", " Original conflict 日本語\n", ""} {
		id, correlation := uuid.New(), uuid.New()
		var scalar *uuid.UUID
		if i != 2 {
			scalar = &correlation
		}
		outcome := "rejected_validation"
		if i == 1 {
			outcome = "rejected_conflict"
		}
		add(id, f.users[0].ID, &missing, outcome, "failed", scalar, scalar, &reason)
		failures[id] = reason
	}
	// A platform_operations row without details.action imports with its outcome as the action;
	// a password_change row without a user subject stays refused.
	operation, password := uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry(id,"rowId",category,"initiatorRole",outcome) VALUES($1,28,'platform_operations','system','operation_succeeded'),($2,29,'password_change','self','observed')`, operation, password)
	require.NoError(t, err)
	absentDetails := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry(id,"rowId",category,"subjectUserId","initiatorRole",outcome,details)
 VALUES($1,30,'email_change',$2,'system','committed',NULL)`, absentDetails, f.users[0].ID)
	require.NoError(t, err)
	absentStart, unattachedCompletion, nullPair := uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry(id,"rowId",category,"subjectUserId","initiatorRole",outcome,"correlationId",details)
 VALUES($1,31,'email_change',$3,'platform_admin','commit_started',$4,'null'::jsonb),
       ($2,32,'email_change',$3,'platform_admin','committed',$4,$5::jsonb)`,
		absentStart, unattachedCompletion, f.users[0].ID, nullPair, details)
	require.NoError(t, err)
	bucket, fileID := f.fileBucket(t, f.users[0].ID), uuid.New()
	key, body := strings.Repeat("a", 64), []byte("Original audit-attributed file bytes")
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "blobs", key), body, 0o600))
	_, err = f.source.Exec(t.Context(), `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy","createdDate") VALUES($1,1,$2,$3,'Original file','application/octet-stream',37,$4,'2012-03-04T05:06:07Z')`, fileID, bucket, key, missing)
	require.NoError(t, err)
	f.fileVisual(t, f.users[0].ID, "avatar", "/api/files/"+fileID.String(), nil)
	var before, after string
	const snapshot = `SELECT md5(jsonb_agg(to_jsonb(a) ORDER BY id)::text) FROM platform_audit_entry a`
	require.NoError(t, f.source.QueryRow(t.Context(), snapshot).Scan(&before))
	f.bindDSNs(t)
	cmd := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private synthetic fixture paths.
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	// The log carries each area's counts and no identifier; the private receipt keeps the identifiers.
	require.True(t, strings.HasSuffix(string(output), "\nimport complete\n"), string(output))
	require.Contains(t, string(output), "\nFIL02/unused read=")
	require.NotRegexp(t, `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`, string(output))
	require.NoError(t, f.source.QueryRow(t.Context(), snapshot).Scan(&after))
	require.Equal(t, before, after)
	// No audit payload-schema row; the exact payload is pinned below.
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	info, err := os.Stat(f.output)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.NotContains(t, string(raw), "old-audit@example.test")
	require.NotContains(t, string(raw), "new-audit@example.test")
	count := report.Counts["audit_entry"]
	require.EqualValues(t, 32, count.Read)
	require.EqualValues(t, 28, count.Written)
	require.EqualValues(t, 4, count.Skipped)
	require.ElementsMatch(t, []uuid.UUID{password, absentDetails, absentStart, unattachedCompletion}, count.SkippedIDs)
	refusal := count.Refusals["source_details_absent"]
	require.EqualValues(t, 2, refusal.Count)
	require.ElementsMatch(t, []uuid.UUID{absentDetails, absentStart}, refusal.IDs)
	require.Equal(t, receipt.Refusal{Count: 1, IDs: []uuid.UUID{unattachedCompletion}}, count.Refusals["source_request_details_absent"])
	var stored bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM audit_entry WHERE id=ANY($1))`,
		[]uuid.UUID{absentDetails, absentStart, unattachedCompletion}).Scan(&stored))
	require.False(t, stored)
	require.Equal(t, failures, count.FailureReasons)
	require.NotContains(t, report.Counts, "audit/source_category/platform_operations")
	require.Equal(t, []uuid.UUID{password}, report.Counts["audit/source_category/other"].SkippedIDs)
	groups := map[string][]uuid.UUID{}
	for _, want := range expected {
		var initiator, effective, correlation *uuid.UUID
		var subject uuid.UUID
		var category, action, role, outcome string
		var actualPayload []byte
		var created time.Time
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT category,action,initiator_id,effective_actor_id,subject_id,initiator_role,outcome,payload,correlation_id,created_at FROM audit_entry WHERE id=$1`, want.id).Scan(&category, &action, &initiator, &effective, &subject, &role, &outcome, &actualPayload, &correlation, &created))
		require.Equal(t, "email_change", category)
		require.Equal(t, "email_change", action)
		require.Equal(t, want.initiator, initiator)
		require.Equal(t, want.initiator, effective)
		require.Equal(t, want.subject, subject)
		require.Equal(t, "platform_admin", role)
		require.Equal(t, want.outcome, outcome)
		require.Equal(t, want.correlation, correlation)
		require.Equal(t, want.created.UTC(), created.UTC())
		require.JSONEq(t, payload, string(actualPayload))
		groups[want.sourceOutcome] = append(groups[want.sourceOutcome], want.id)
	}
	for outcome, ids := range groups {
		got := report.Counts["audit/source_outcome/"+outcome]
		require.EqualValues(t, len(ids), got.Read)
		require.EqualValues(t, len(ids), got.Written)
		require.ElementsMatch(t, ids, got.AlteredIDs)
		require.Nil(t, got.FailureReasons)
	}
	for _, id := range []uuid.UUID{missing, requestCreator, missingSubject} {
		var valid bool
		reason := "legacy audit actor absent"
		if id == requestCreator {
			reason = "legacy request creator absent"
		}
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.entity_type='parked_actor' AND p.parked_from='user' AND p.mode='scrub' AND e.parent_id=platform_id()
 AND e.created_by=c.id AND p.parked_by=c.id AND p.reason=$2 AND NOT EXISTS(SELECT FROM credential WHERE actor_id=e.id) AND NOT EXISTS(SELECT FROM profile WHERE entity_id=e.id)
 FROM entity e JOIN parked_actor p USING(id) CROSS JOIN entity c WHERE e.id=$1 AND c.entity_type='service_actor' AND c.handle='core'`, id, reason).Scan(&valid))
		require.True(t, valid)
	}
	var original uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT created_by FROM entity WHERE id=$1`, requests[len(requests)-1].ID).Scan(&original))
	require.Equal(t, requestCreator, original)
	var name string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT f.created_by,b.name FROM file f JOIN blob b USING(content_hash)
 JOIN blob_replica r USING(content_hash) WHERE f.id=$1 AND r.target='fixture' AND r.state='present'`, fileID).Scan(&original, &name))
	require.Equal(t, missing, original)
	require.Equal(t, name, f.migratedBlob(t, key, body))
	var clean bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM audit_entry WHERE id=$1) AND EXISTS(SELECT FROM audit_entry WHERE id=$3 AND action='operation_succeeded') AND NOT EXISTS(SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgenabled='D') AND NOT EXISTS(SELECT FROM parked_actor WHERE id=$2)`, password, f.users[1].ID, operation).Scan(&clean))
	require.True(t, clean)
}

func TestImporterHistoricalAuditRefusals(t *testing.T) {
	for _, problem := range []string{"unknown_outcome", "unknown_key", "missing_start", "ambiguous_start", "subject_mismatch", "unloaded_initiator", "unloaded_subject", "null_subject"} {
		t.Run(problem, func(t *testing.T) {
			f := newImportFixture(t, "Audit subject", "Original administrator")
			start, second, id, correlation, unloaded := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			initiator, subject := &f.users[1].ID, &f.users[0].ID
			outcome := "committed"
			details := `{"oldEmail":"old@example.test","newEmail":"new@example.test","reason":"Original reason","approver":{"name":"Original approver","role":"Original role"}}`
			switch problem {
			case "unknown_outcome":
				outcome = "rolled_back"
			case "unknown_key":
				details = strings.TrimSuffix(details, "}") + `,"unmapped":"original"}`
			case "unloaded_initiator", "unloaded_subject":
				_, err := f.source.Exec(t.Context(), `INSERT INTO actor(id,version,type,"nameID") VALUES($1,1,'user','original-unloaded-user')`, unloaded)
				require.NoError(t, err)
				if problem == "unloaded_initiator" {
					initiator = &unloaded
				} else {
					subject = &unloaded
				}
			case "null_subject":
				subject = nil
			}
			if problem != "missing_start" {
				_, err := f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry(id,"rowId",category,"subjectUserId","initiatorUserId","initiatorRole",outcome,"correlationId",details) VALUES($1,1,'email_change',$2,$3,'platform_admin','commit_started',$4,$5)`, start, subject, initiator, correlation, details)
				require.NoError(t, err)
			}
			if problem == "ambiguous_start" {
				_, err := f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry SELECT $1,"createdDate","updatedDate",version,2,category,"subjectUserId","initiatorUserId","initiatorRole",outcome,"failureReason","correlationId",details,"subjectOrganizationId" FROM platform_audit_entry WHERE id=$2`, second, start)
				require.NoError(t, err)
			}
			if problem == "subject_mismatch" {
				subject = &f.users[1].ID
			}
			_, err := f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry(id,"rowId",category,"subjectUserId","initiatorUserId","initiatorRole",outcome,"correlationId",details) VALUES($1,3,'email_change',$2,$3,'platform_admin',$4,$5,$6)`, id, subject, initiator, outcome, correlation, details)
			require.NoError(t, err)
			var before, after string
			const snapshot = `SELECT md5(jsonb_agg(to_jsonb(a) ORDER BY id)::text) FROM platform_audit_entry a`
			require.NoError(t, f.source.QueryRow(t.Context(), snapshot).Scan(&before))
			f.bindDSNs(t)
			cmd := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private synthetic fixture paths.
			output, err := cmd.CombinedOutput()
			require.Error(t, err, string(output))
			state := "23514"
			if problem == "unloaded_initiator" || problem == "unloaded_subject" {
				state = "23503"
			}
			if problem == "unknown_outcome" || problem == "null_subject" {
				state = "23502"
			}
			require.Contains(t, string(output), "SQLSTATE "+state)
			require.NotContains(t, string(output), "import complete")
			_, err = os.Stat(f.output)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.NoError(t, f.source.QueryRow(t.Context(), snapshot).Scan(&after))
			require.Equal(t, before, after)
			var rolledBack bool
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM audit_entry) AND NOT EXISTS(SELECT FROM entity WHERE id=ANY($1)) AND NOT EXISTS(SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgenabled='D')`, []uuid.UUID{f.users[0].ID, unloaded}).Scan(&rolledBack))
			require.True(t, rolledBack)
		})
	}
}

func TestImporterPreparationRefusesUnapprovedSource(t *testing.T) {
	for _, kind := range []string{"hierarchy", "shape", "definition"} {
		t.Run(kind, func(t *testing.T) {
			f := newImportFixture(t, "Source preservation host")
			var err error
			switch kind {
			case "hierarchy":
				_, err = f.source.Exec(t.Context(), `UPDATE space SET level=2 WHERE id=$1`, f.spaces[8])
			case "shape":
				_, err = f.source.Exec(t.Context(), `UPDATE space SET level=CASE WHEN id=$1 THEN 3 ELSE 2 END WHERE id=ANY($2::uuid[])`, f.spaces[6], []uuid.UUID{f.spaces[6], f.spaces[8]})
			default:
				_, err = f.source.Exec(t.Context(), `UPDATE role SET credential=jsonb_set(credential,'{type}','"unknown"')
 WHERE id=(SELECT id FROM role ORDER BY id LIMIT 1)`)
			}
			require.NoError(t, err)
			before := f.preparationSnapshot(t)
			f.bindDSNs(t)
			data, err := f.run(t)
			require.Error(t, err)
			require.Contains(t, string(data), "source refused before any write")
			reason := "space-hierarchy-disagreement"
			if kind == "definition" {
				reason = "space-role-definition-scope"
			}
			require.Contains(t, string(data), reason)
			require.Equal(t, before, f.preparationSnapshot(t))
			_, err = os.Stat(f.output)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestImporterCensusReportsShapeRefusals(t *testing.T) {
	f := newImportFixture(t, "Census host")
	ctx := t.Context()
	root, child, deep := f.spaces[9], f.spaces[11], f.spaces[10]
	_, err := f.source.Exec(ctx, `UPDATE space SET level=2,"parentSpaceId"=$2 WHERE id=$1`, deep, f.spaces[2])
	require.NoError(t, err)
	_, err = f.source.Exec(ctx, `UPDATE space SET level=2,"parentSpaceId"=$2 WHERE id=$1`, child, root)
	require.NoError(t, err)
	_, err = f.source.Exec(ctx, `UPDATE role r SET credential=jsonb_set(credential,'{type}','"unknown"')
 FROM space s JOIN community c ON c.id=s."communityId" WHERE r."roleSetId"=c."roleSetId" AND r.name='lead' AND s.id=$1`, root)
	require.NoError(t, err)
	f.bindDSNs(t)
	require.NoError(t, os.WriteFile(f.output, []byte("previous receipt"), 0o644)) // #nosec G306 -- a readable earlier receipt is the case under test.
	require.NoError(t, os.Chmod(f.output, 0o644))                                 // #nosec G302 -- the run must narrow it to 0600.

	data, err := f.run(t, "--census")
	require.NoError(t, err, string(data))
	require.Contains(t, string(data), "census complete")
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	info, err := os.Stat(f.output)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	var result struct {
		Counts actors.Report
		Census map[string]map[string]int64
		Trial  bool
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	require.True(t, result.Trial)
	require.EqualValues(t, 2, result.Census["space-role-definition-scope"]["space"])
	require.EqualValues(t, 2, result.Census["union"]["space"])
	spaces := result.Counts["source_census/space"]
	require.ElementsMatch(t, []uuid.UUID{root, child}, spaces.SkippedIDs)
	require.EqualValues(t, 1, spaces.Refusals["space-role-definition-scope"].Count)
	require.Equal(t, []uuid.UUID{root}, spaces.Refusals["space-role-definition-scope"].IDs)
	require.Equal(t, []uuid.UUID{child}, spaces.Refusals["space-parent-missing"].IDs)
	require.EqualValues(t, 161, result.Counts["role"].Written)
	require.Len(t, result.Counts["space"].AlteredIDs, 6)
	var parent uuid.UUID
	require.NoError(t, f.target.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, f.importedSpaceID(t, deep)).Scan(&parent))
	require.Equal(t, f.importedSpaceID(t, f.spaces[1]), parent)
}

func TestImporterLoadsEachOrdinarySpaceOnce(t *testing.T) {
	f := newImportFixture(t, "Space graph host")
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	var spaces, regenerated int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER (WHERE uuid_extract_version(id)=7)
 FROM space`).Scan(&spaces, &regenerated))
	require.Equal(t, len(f.spaces), spaces)
	require.Equal(t, spaces, regenerated)
	var mapped int
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT count(*) FROM import_mapping.entity_ids
 WHERE source_table='space'`).Scan(&mapped))
	require.Equal(t, spaces, mapped)
	var mapInTarget bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT to_regnamespace('import_mapping') IS NOT NULL`).Scan(&mapInTarget))
	require.False(t, mapInTarget)
}

func TestImporterPreparationAcceptsCleanSource(t *testing.T) {
	f := newImportFixture(t, "Clean source host")
	ctx := t.Context()
	_, err := f.source.Exec(ctx, `UPDATE space SET "parentSpaceId"=CASE WHEN id=$1 THEN NULL ELSE $2::uuid END
 WHERE id=ANY($3)`, f.spaces[3], f.spaces[1], []uuid.UUID{f.spaces[3], f.spaces[6], f.spaces[7]})
	require.NoError(t, err)
	_, err = f.source.Exec(ctx, `UPDATE role r SET credential=jsonb_set(r.credential,'{resourceID}',to_jsonb(s.id::text))
 FROM space s JOIN community c ON c.id=s."communityId" WHERE r."roleSetId"=c."roleSetId"`)
	require.NoError(t, err)
	_, err = f.source.Exec(ctx, `UPDATE space SET "aboutId"=NULL WHERE id=$1`, f.spaces[8])
	require.NoError(t, err)
	before := f.preparationSnapshot(t)
	f.bindDSNs(t)
	data, err := f.run(t)
	require.NoError(t, err, string(data))
	require.Equal(t, before, f.preparationSnapshot(t))
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var result struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Empty(t, result.Counts["space"].AlteredIDs)
	require.Empty(t, result.Counts["role"].AlteredIDs)
	require.EqualValues(t, 1, result.Counts["source_census/space"].Refusals["space-about-missing"].Count)
	require.Equal(t, []uuid.UUID{f.spaces[8]}, result.Counts["source_census/space"].Refusals["space-about-missing"].IDs)
}

func TestImporterOpensSynapseCaptureReadOnly(t *testing.T) {
	f := newImportFixture(t, "Synapse capture fixture")
	capture := testkit.EmptyDatabase(t)
	f.bindDSNs(t)
	captureDSN := filepath.Join(f.dir, "synapse.dsn")
	writeFixtureDSN(t, captureDSN, capture)
	var readOnly string
	var stdout bytes.Buffer
	err := actors.Command(t.Context(), []string{
		"--source-dsn-file", filepath.Join(f.dir, "source.dsn"),
		"--target-dsn-file", filepath.Join(f.dir, "target.dsn"),
		"--out", f.output,

		"--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json"),
		"--synapse-dsn-file", captureDSN,
	}, &stdout, func(inputs actors.Inputs) []actors.Family {
		return []actors.Family{func(ctx context.Context, _, _ pgx.Tx, _ actors.Report) error {
			return inputs.Synapse.QueryRow(ctx, `SHOW transaction_read_only`).Scan(&readOnly)
		}}
	})
	require.NoError(t, err, stdout.String())
	require.Equal(t, "on", readOnly)
}

func TestImporterUndeclaredRootPlanRefuses(t *testing.T) {
	f := newImportFixture(t, "Undeclared plan host")
	_, err := f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,'space-feature-unmapped','',$2)`, uuid.New(), f.spaces[0])
	require.NoError(t, err)
	before := f.preparationSnapshot(t)
	f.bindDSNs(t)
	data, err := f.run(t)
	require.Error(t, err)
	require.Contains(t, string(data), "undeclared credential type space-feature-unmapped")
	require.Equal(t, before[2], f.preparationSnapshot(t)[2])
	_, err = os.Stat(f.output)
	require.ErrorIs(t, err, os.ErrNotExist)
}
