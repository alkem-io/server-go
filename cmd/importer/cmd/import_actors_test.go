package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func (f *importFixture) report(t *testing.T) actors.Report {
	t.Helper()
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	return report.Counts
}

func TestImporterPreservesUsersWithCaseDuplicateEmails(t *testing.T) {
	f := newImportFixture(t, "Original identity holder", "Membership primary", "Third account",
		"Earlier account", "Later tied account", "Standalone account", "Existing alias holder",
		"Primary with its own identity", "Duplicate with another identity")
	incoming := []string{"Team@Example.Test", "TEAM@example.test", "team@EXAMPLE.TEST",
		"PAIR@example.test", "pair@Example.Test", "Only@Example.Test", "Duplicated_1_PAIR@example.test",
		"Distinct@Example.Test", "distinct@EXAMPLE.TEST"}
	wanted := []string{"duplicated_1_team@example.test", "team@example.test", "duplicated_2_team@example.test",
		"pair@example.test", "duplicated_2_pair@example.test", "only@example.test", "duplicated_1_pair@example.test",
		"distinct@example.test", "duplicated_1_distinct@example.test"}
	years := []int{2017, 2021, 2019, 2018, 2019, 2020, 2020, 2018, 2019}
	for i, user := range f.users {
		f.exec(t, `UPDATE "user" SET email=$2 WHERE id=$1`, user.ID, incoming[i])
		f.exec(t, `UPDATE actor SET "createdDate"=make_timestamptz($2,1,1,0,0,0,'UTC') WHERE id=$1`, user.ID, years[i])
	}
	pairIdentity, primaryIdentity, otherIdentity, role := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	f.exec(t, `UPDATE "user" SET "authenticationID"=$2 WHERE id=$1`, f.users[4].ID, pairIdentity)
	f.exec(t, `UPDATE "user" SET "authenticationID"=$2 WHERE id=$1`, f.users[7].ID, primaryIdentity)
	f.exec(t, `UPDATE "user" SET "authenticationID"=$2 WHERE id=$1`, f.users[8].ID, otherIdentity)
	f.exec(t, `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,'platform-resource-admin','',$2)`, role, f.users[1].ID)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	for i, user := range f.users {
		var email, title string
		var binding *string
		var accountRole bool
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT u.email,p.display_name,b.external_id,
 EXISTS(SELECT FROM credential c WHERE c.actor_id=u.id AND c.resource_id=$2 AND c.role::text='admin')
 FROM "user" u JOIN profile p ON p.entity_id=u.id
 LEFT JOIN identity_binding b ON b.actor_id=u.id AND b.provider='kratos' WHERE u.id=$1`,
			user.ID, user.AccountID).Scan(&email, &title, &binding, &accountRole))
		require.Equal(t, wanted[i], email)
		require.Equal(t, user.Title, title)
		require.True(t, accountRole, "the account role remains with the original user")
		switch i {
		case 1:
			require.Equal(t, new(f.users[0].AuthID.String()), binding)
		case 3:
			require.Equal(t, new(pairIdentity.String()), binding)
		case 7:
			require.Equal(t, new(primaryIdentity.String()), binding)
		default:
			require.Nil(t, binding)
		}
		require.NotContains(t, string(output), user.ID.String())
	}
	counts := f.report(t)
	require.EqualValues(t, 3, counts["user/duplicate_email_groups"].Written)
	require.ElementsMatch(t, []uuid.UUID{f.users[1].ID, f.users[3].ID, f.users[7].ID}, counts["user/duplicate_email_groups"].AlteredIDs)
	require.EqualValues(t, 4, counts["user/duplicate_email_users"].Written)
	require.ElementsMatch(t, []uuid.UUID{f.users[0].ID, f.users[2].ID, f.users[4].ID, f.users[8].ID}, counts["user/duplicate_email_users"].AlteredIDs)
	require.Equal(t, actors.Count{Read: 1, Skipped: 1, SkippedIDs: []uuid.UUID{f.users[8].ID}},
		counts["user/duplicate_email_unbound_identity"])
}

// Every legacy verification machine state lands as its same-named declared state, a missing
// machine state as the legacy initial not_verified; only manually_verified carries the unrecorded verifier.
func TestImporterOrganizationVerificationStatesPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Verification user")
	states := map[string]*string{"not_verified": nil, "verification_pending": new(`{"value":"verificationPending"}`),
		"rejected": new(`{"value":"rejected"}`), "archived": new(`{"value":"archived"}`), "manually_verified": new(`{"value":"manuallyVerified"}`)}
	orgs := map[string]uuid.UUID{}
	for state, machine := range states {
		var value any
		if machine != nil {
			value = *machine
		}
		orgs[state] = f.addOrganization(t, "Organization "+state, "org-"+state, `{}`, "").ID
		_, err := f.source.Exec(t.Context(), `UPDATE lifecycle l SET "machineState"=$2 FROM organization_verification v, organization o
 WHERE o.id=$1 AND v.id=o."verificationId" AND l.id=v."lifecycleId"`, orgs[state], value)
		require.NoError(t, err)
	}
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var unrecorded uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-verifier'`).Scan(&unrecorded))
	for state, id := range orgs {
		var actual string
		var verifier *uuid.UUID
		var declared bool
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT o.verification_state,o.verified_by,EXISTS(SELECT FROM lifecycle_state s
 WHERE s.kind='organization:verification' AND s.state=o.verification_state) FROM organization o WHERE o.id=$1`, id).Scan(&actual, &verifier, &declared))
		require.Equal(t, state, actual)
		require.True(t, declared, state)
		if state == "manually_verified" {
			require.Equal(t, unrecorded, *verifier)
		} else {
			require.Nil(t, verifier, state)
		}
	}
}

func TestImporterOrganizationUndeclaredVerificationStateRefuses(t *testing.T) {
	f := newImportFixture(t, "Verification user")
	f.addOrganization(t, "Unknown state organization", "org-unknown", `{}`, `{"value":"unheardOf"}`)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.Error(t, err)
	require.Contains(t, string(output), "no declared organization:verification state")
	var populated bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM organization)`).Scan(&populated))
	require.False(t, populated)
}

// USR02: the remaining user settings.
func TestImporterUserSettingsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Settings user", "Default settings user", "Stale home user")
	_, err := f.source.Exec(t.Context(), `UPDATE user_settings s SET language='nl',"designVersion"=2,
 "homeSpace"=jsonb_build_object('spaceID',$2::text,'autoRedirect',true),
 privacy='{"contributionRolesPubliclyVisible":false}',
 communication='{"allowOtherUsersToSendMessages":true,"allowOtherUsersToContactViaEmail":true}',
 assistant='{"enabledCapabilities":[{"capability":"search_content","enabled":true},{"capability":"create_whiteboard","enabled":false},
 {"capability":"update_whiteboard_content","enabled":true},{"capability":"analyze_whiteboard","enabled":true}]}'
 FROM "user" u WHERE u.id=$1 AND s.id=u."settingsId"`, f.users[0].ID, f.spaces[0])
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE user_settings s SET language='',"homeSpace"='{"spaceID":null,"autoRedirect":false}',
 privacy='{"contributionRolesPubliclyVisible":true}',communication='{"allowOtherUsersToContactViaEmail":false}',
 assistant='{"enabledCapabilities":[]}' FROM "user" u WHERE u.id=$1 AND s.id=u."settingsId"`, f.users[1].ID)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE user_settings s SET "homeSpace"=jsonb_build_object('spaceID',$2::text,'autoRedirect',true)
 FROM "user" u WHERE u.id=$1 AND s.id=u."settingsId"`, f.users[2].ID, uuid.New())
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	attribute := func(user uuid.UUID, name string) (value json.RawMessage) {
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name=$2`, user, name).Scan(&value))
		return value
	}
	settings := map[string]any{}
	require.NoError(t, json.Unmarshal(attribute(f.users[0].ID, "user_settings"), &settings))
	require.Equal(t, "nl", settings["language"])
	var home uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT target_id FROM import_mapping.entity_ids
 WHERE source_table='space' AND source_id=$1`, f.spaces[0]).Scan(&home))
	require.Equal(t, map[string]any{"id": home.String(), "auto_redirect": true}, settings["home_space"])
	require.Equal(t, false, settings["contribution_roles_publicly_visible"])
	require.NotContains(t, settings, "design_version")
	var defaultOnly int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity_attribute a JOIN attribute_type t
 ON t.id=a.attribute_type_id WHERE a.entity_id IN ($1,$2) AND (t.namespace,t.name)=('core','user_settings')`,
		f.users[1].ID, f.users[2].ID).Scan(&defaultOnly))
	require.Zero(t, defaultOnly, "default-only and unresolved-home-only settings omit their row")
	for i, want := range []bool{true, false, false} {
		var consent bool
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (value).boolean_value FROM entity_fact
 WHERE entity_id=$1 AND entity_type='user' AND fact_id='email_contact'`, f.users[i].ID).Scan(&consent))
		require.Equal(t, want, consent)
	}
	var shadowCopies int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id WHERE t.namespace='core' AND t.name='email_contact'`).Scan(&shadowCopies))
	require.Zero(t, shadowCopies)
	var unresolved int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity_attribute a WHERE a.value#>>'{home_space,id}' IS NOT NULL
 AND NOT EXISTS(SELECT FROM space s WHERE s.id::text=a.value#>>'{home_space,id}')`).Scan(&unresolved))
	require.Zero(t, unresolved, "every imported home space names an imported space")
	var selected []string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT COALESCE(array_agg(c.value ORDER BY l.sort_order),'{}') FROM label l
 JOIN choice c ON c.id=l.value_id JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type t ON t.id=s.attribute_type_id
 WHERE l.entity_id=$1 AND t.namespace='core' AND t.name='assistant_capabilities'`, f.users[0].ID).Scan(&selected))
	require.Equal(t, []string{"analyze_whiteboard", "search_content"}, selected)
	counts := f.report(t)
	require.Equal(t, actors.Count{Read: 3, Written: 1, Skipped: 2}, counts["user_settings"])
	require.Equal(t, actors.Count{Read: 3, Written: 2, Skipped: 1, SkippedIDs: []uuid.UUID{f.users[0].ID}}, counts["user_settings/assistant_capability"])
	require.EqualValues(t, len(f.users), counts["user_settings/design_version"].Skipped) // NOT NULL in legacy: every stored value dropped
	homes := counts["USR02/home_space"]
	require.Equal(t, [3]int64{2, 1, 1}, [3]int64{homes.Read, homes.Written, homes.Skipped})
	require.Equal(t, []uuid.UUID{f.users[2].ID}, homes.Refusals["home_space_unresolved"].IDs)
}

// PRO05: legacy skills/keywords/capabilities tagsets land as the declared choice sets of the same name;
// OrganizationRoles stays dropped and counted (PRO08). PRO07: every account gets its legacy account About.
func TestImporterActorTagsetsAndAccountProfilesPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Tagged user")
	org := f.addOrganization(t, "Tagged organization", "tagged-organization", `{}`, `{"value":"notVerified"}`)
	dropped := uuid.New()
	for _, tag := range []struct {
		owner      uuid.UUID
		name, tags string
		id         uuid.UUID
	}{{f.users[0].ID, "skills", "Go,SQL,go", uuid.New()}, {f.users[0].ID, "keywords", "", uuid.New()},
		{f.users[0].ID, "OrganizationRoles", "Discarded", dropped}, {org.ID, "keywords", "Energy,Water", uuid.New()},
		{org.ID, "capabilities", "Consulting", uuid.New()}} {
		_, err := f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1,1,$2,'freeform',$3,"profileId" FROM actor WHERE id=$4`, tag.id, tag.name, tag.tags, tag.owner)
		require.NoError(t, err)
	}
	accountProfile := uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO profile(id,version,"displayName",type,"updatedDate") VALUES($1,1,'Organization account','account','2019-01-02Z')`, accountProfile)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE actor SET "profileId"=$1 WHERE id=$2`, accountProfile, org.AccountID)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	values := func(owner uuid.UUID, attribute string) (tags []string) {
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT COALESCE(array_agg(c.value ORDER BY c.sort_order),'{}') FROM choice_set s
 JOIN attribute_type t ON t.id=s.attribute_type_id JOIN choice c ON c.choice_set_id=s.id
 JOIN label l ON l.value_id=c.id AND l.entity_id=s.owner_entity_id
 WHERE s.owner_entity_id=$1 AND t.namespace='core' AND t.name=$2`, owner, attribute).Scan(&tags))
		return tags
	}
	require.Equal(t, []string{"Go", "SQL"}, values(f.users[0].ID, "skills"))
	require.Empty(t, values(f.users[0].ID, "keywords"))
	require.Equal(t, []string{"Energy", "Water"}, values(org.ID, "keywords"))
	require.Equal(t, []string{"Consulting"}, values(org.ID, "capabilities"))
	counts := f.report(t)
	require.Equal(t, []uuid.UUID{dropped}, counts["profile_tagset"].SkippedIDs)
	var title string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT display_name FROM profile WHERE entity_id=$1`, org.AccountID).Scan(&title))
	require.Equal(t, "Organization account", title)
	require.Equal(t, []uuid.UUID{f.users[0].AccountID}, counts["account_profile/source_absent"].SkippedIDs)
}

func TestImporterTagsetOnUndeclaredEntityTypeRefuses(t *testing.T) {
	f := newImportFixture(t, "Mis-tagged user")
	org := f.addOrganization(t, "Mis-tagged organization", "mistagged-organization", `{}`, `{"value":"notVerified"}`)
	_, err := f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1,1,'skills','freeform','Not for organizations',"profileId" FROM actor WHERE id=$2`, uuid.New(), org.ID)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.Error(t, err)
	require.Contains(t, string(output), "does not apply to")
}

// CFG03 (002:67-80): users' MCP API keys keep id, hash, scopes and dates; an inactive key is revoked at its updatedDate
// by the unrecorded revoker; assistant bootstrap keys, bad hashes, scopes and IPs and orphans are counted refusals.
func TestImporterAPIKeysPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Key holder")
	user, org := f.users[0].ID, f.addOrganization(t, "Key organization", "key-organization", `{}`, `{"value":"notVerified"}`).ID
	hash := func(b byte) string { return strings.Repeat(fmt.Sprintf("%02x", b), 32) }
	keys := map[string]uuid.UUID{}
	for _, k := range []struct {
		name, hash, scopes string
		user, actor        *uuid.UUID
		active             bool
		ip                 string
	}{
		{"active", hash(1), `[{"operations":["tools","read","tools"]}]`, &user, nil, true, "192.0.2.7"},
		{"revoked", hash(2), `[{"operations":["read"]}]`, &user, nil, false, ""},
		{"assistant", hash(3), `[{"operations":["tools"]}]`, nil, &org, true, ""},
		{"undeclared", hash(4), `[{"operations":["write"]}]`, &user, nil, true, ""},
		{"empty", hash(5), `[]`, &user, nil, true, ""},
		{"malformed", "not-a-hash", `[{"operations":["read"]}]`, &user, nil, true, ""},
		{"bad-ip", hash(6), `[{"operations":["read"]}]`, &user, nil, true, "300.1.1.1"},
		{"orphan", hash(7), `[{"operations":["read"]}]`, new(uuid.New()), nil, true, ""},
	} {
		keys[k.name] = uuid.New()
		_, err := f.source.Exec(t.Context(), `INSERT INTO mcp_api_key(id,version,"createdDate","updatedDate","keyHash",name,description,"userId","actorId",scopes,
 "expiresAt","lastUsedAt","lastUsedFromIp","isActive") VALUES($1,1,'2025-01-02 03:04:05','2025-06-07 08:09:10',$2,$3,'Exact description',$4,$5,$6,
 '2030-01-01 00:00:00',NULL,$7,$8)`, keys[k.name], k.hash, k.name, k.user, k.actor, k.scopes, k.ip, k.active)
		require.NoError(t, err)
	}
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var scopes []string
	var ip *string
	var created time.Time
	var revoked *time.Time
	var hashed bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT scopes,host(last_used_from_ip),created_at,revoked_at,key_hash=decode($2,'hex')
 FROM api_key WHERE id=$1 AND actor_id=$3 AND name='active' AND description='Exact description'`, keys["active"], hash(1), user).Scan(&scopes, &ip, &created, &revoked, &hashed))
	require.Equal(t, []string{"tools", "read"}, scopes)
	require.Equal(t, "192.0.2.7", *ip)
	require.Equal(t, time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC), created.UTC())
	require.Nil(t, revoked)
	require.True(t, hashed)
	var revoker uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT revoked_at,revoked_by FROM api_key WHERE id=$1 AND last_used_from_ip IS NULL`, keys["revoked"]).Scan(&revoked, &revoker))
	require.Equal(t, time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC), revoked.UTC())
	var unrecorded uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-revoker'`).Scan(&unrecorded))
	require.Equal(t, unrecorded, revoker)
	var written int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM api_key`).Scan(&written))
	require.Equal(t, 2, written)
	counts := f.report(t)["CFG03"]
	require.EqualValues(t, 8, counts.Read)
	require.EqualValues(t, 2, counts.Written)
	for reason, name := range map[string]string{"assistant_bootstrap_key": "assistant", "undeclared_scope": "undeclared", "empty_scopes": "empty",
		"malformed_key_hash": "malformed", "invalid_last_used_ip": "bad-ip", "source_orphan": "orphan"} {
		require.Equal(t, []uuid.UUID{keys[name]}, counts.Refusals[reason].IDs, reason)
	}
}

// MEM01: refusal reasons (implicit audience, retired user groups); the legacy subspace-admin credential lands
// as inviter on the parent space it names. MEM07: per-role-set
// policies are not imported by design; the roles whose policy
// varies within their role-set type and name are counted with their ids.
func TestImporterCredentialAndRolePolicyRefusalsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Refused credential holder")
	group, subspaceAdmin := uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES
 ($1,1,'user-group-member','',$3),($2,1,'space-subspace-admin',$4::uuid::text,$3)`, group, subspaceAdmin, f.users[0].ID, f.spaces[0])
	require.NoError(t, err)
	var lead uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `UPDATE role r SET "organizationPolicy"='{"minimum":0,"maximum":9}'
 FROM community c JOIN space s ON s."communityId"=c.id WHERE s.id=$1 AND r."roleSetId"=c."roleSetId" AND r.name='lead' RETURNING r.id`, f.spaces[0]).Scan(&lead))
	var leads []uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT array_agg(r.id ORDER BY r.id) FROM role r JOIN role_set s ON s.id=r."roleSetId"
 WHERE r.name='lead' AND s.type=(SELECT s2.type FROM role r2 JOIN role_set s2 ON s2.id=r2."roleSetId" WHERE r2.id=$1)`, lead).Scan(&leads))
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	counts := f.report(t)
	refusals := counts["MEM01"].Refusals
	require.Equal(t, []uuid.UUID{group}, refusals["retired_user_group"].IDs)
	require.NotContains(t, refusals, "subspace_admin_derived")
	var inviter bool
	// the fill trigger stays enabled through the import, so the landed credential carries both entity types
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM credential WHERE id=$1 AND actor_id=$2 AND resource_id=$3 AND role::text='inviter'
 AND actor_type='user' AND resource_type='space')`,
		subspaceAdmin, f.users[0].ID, f.importedSpaceID(t, f.spaces[0])).Scan(&inviter))
	require.True(t, inviter, "a subspace admin is inviter on the parent space")
	require.EqualValues(t, len(f.users), refusals["implicit_audience"].Count) // the fixture's global-registered credentials
	require.Equal(t, counts["MEM01"].Read, counts["MEM01"].Written+counts["MEM01"].Skipped)
	require.Empty(t, counts["MEM07"].Refusals)
	require.ElementsMatch(t, leads, counts["MEM07/not_imported_by_design"].SkippedIDs)
	require.Contains(t, leads, lead)
}

// An organization_administration
// row naming both the organisation and the user lands with the organisation as subject_id, its original details as
// payload and the user kept there as subjectUserId.
func TestImporterOrganizationAdministrationAuditPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Associate", "Organisation administrator")
	org := f.addOrganization(t, "Audited organization", "audited-organization", `{}`, `{"value":"notVerified"}`).ID
	dual, orgOnly := uuid.New(), uuid.New()
	details := `{"action":"invite_user","roleSetId":"00000000-0000-0000-0000-0000000000aa","roles":["admin"]}`
	_, err := f.source.Exec(t.Context(), `INSERT INTO platform_audit_entry
 (id,"rowId",category,"subjectUserId","subjectOrganizationId","initiatorUserId","initiatorRole",outcome,details)
 VALUES($1,1,'organization_administration',$3,$4,$5,'platform_support','operation_succeeded',$6),
 ($2,2,'organization_administration',NULL,$4,$5,'platform_support','operation_succeeded','{"action":"invite_email","roleSetId":"00000000-0000-0000-0000-0000000000aa"}')`,
		dual, orgOnly, f.users[0].ID, org, f.users[1].ID, details)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var subject uuid.UUID
	var payload string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT subject_id,payload::text FROM audit_entry WHERE id=$1 AND category='organization_administration'`, dual).Scan(&subject, &payload))
	require.Equal(t, org, subject)
	var expected map[string]any
	require.NoError(t, json.Unmarshal([]byte(details), &expected))
	expected["subjectUserId"] = f.users[0].ID.String()
	raw, err := json.Marshal(expected)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), payload)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT subject_id,payload::text FROM audit_entry WHERE id=$1`, orgOnly).Scan(&subject, &payload))
	require.Equal(t, org, subject)
	require.JSONEq(t, `{"action":"invite_email","roleSetId":"00000000-0000-0000-0000-0000000000aa"}`, payload)
	counts := f.report(t)
	require.NotContains(t, counts, "audit/refused/dual_subject")
	require.Equal(t, actors.Count{Read: 2, Written: 2, SkippedIDs: []uuid.UUID{}}, counts["audit/category/organization_administration"])
}

// MEM10: a guest-enabled legacy whiteboard gets one
// open guest-contributor offer attributed to the core service actor. It expires 30 days after import.
// A whiteboard without the public-access global-guest rule gets none.
func TestImporterCourtesyOffersPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Board author")
	enabled, plain := f.framedCallout(t, f.spaces[3], "whiteboard"), f.framedCallout(t, f.spaces[4], "whiteboard")
	guestBoard, plainBoard, guestPolicy, plainPolicy := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	rules := `[{"name":"public-access","grantedPrivileges":["read","contribute"],"cascade":false,"criterias":[{"type":"global-guest","resourceID":""}]}]` //nolint:misspell // legacy policy JSON key
	f.exec(t, `INSERT INTO authorization_policy(id,version,"credentialRules","privilegeRules",type) VALUES($5,1,$7::jsonb,'[]','whiteboard'),($6,1,'[]','[]','whiteboard');
 INSERT INTO whiteboard(id,version,"nameID","contentUpdatePolicy","previewSettings","createdBy","authorizationId") VALUES($1,1,'guest-board','contributors','{}',$8,$5),
 ($2,1,'plain-board','contributors','{}',$8,$6);
 UPDATE callout_framing SET "whiteboardId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$3);
 UPDATE callout_framing SET "whiteboardId"=$2 WHERE id=(SELECT "framingId" FROM callout WHERE id=$4)`,
		guestBoard, plainBoard, enabled, plain, guestPolicy, plainPolicy, rules, f.users[0].ID)
	f.bindDSNs(t)
	started := time.Now()
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	document := guestBoard // the saved id map (source side) lists only regenerated ids
	var mapped []uuid.UUID
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT COALESCE(array_agg(target_id),'{}') FROM import_mapping.entity_ids
 WHERE source_table='whiteboard' AND source_id=$1`, guestBoard).Scan(&mapped))
	if len(mapped) == 1 {
		document = mapped[0]
	}
	var n int
	var issuer, core uuid.UUID
	var roles []string
	var state, fact string
	var expires time.Time
	var hashed bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) OVER (),e.created_by,
 (SELECT id FROM entity WHERE entity_type='service_actor' AND handle='core'),r.roles::text[],r.state,r.expires_at,
 octet_length(r.token_hash)=32 AND r.use_limit IS NULL,(f.value).string_value
 FROM membership_request r JOIN entity e ON e.id=r.id JOIN entity_fact f ON f.entity_id=r.id AND f.fact_id='lifecycle_state'
 WHERE e.parent_id=$1 AND r.kind='membership_offer'`, document).Scan(&n, &issuer, &core, &roles, &state, &expires, &hashed, &fact))
	require.Equal(t, 1, n)
	require.Equal(t, core, issuer)
	require.Equal(t, []string{"guest-contributor"}, roles)
	require.Equal(t, "open", state)
	require.Equal(t, "open", fact)
	require.True(t, hashed)
	require.WithinDuration(t, started.Add(30*24*time.Hour), expires, time.Minute)
	var others int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM membership_request r JOIN entity e ON e.id=r.id
 WHERE r.kind='membership_offer' AND e.parent_id<>$1`, document).Scan(&others))
	require.Zero(t, others) // the plain whiteboard has none
	counts := f.report(t)
	require.Equal(t, actors.Count{Read: 1, Written: 1}, counts["MEM10"])
	require.Equal(t, actors.Count{Written: 1, AlteredIDs: []uuid.UUID{guestBoard}}, counts["import_created_offer/courtesy"])
}

// NOT03: the store apps' device tokens become push devices on their platform's transport, so a user is reached after
// the switch without opening the app first. A token of a platform Core has no transport for is refused, not guessed.
func TestImporterNativeDeviceTokensPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Token holder")
	ios, android, unknown := uuid.New(), uuid.New(), uuid.New()
	iosEndpoint, androidEndpoint, unknownEndpoint := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.exec(t, `INSERT INTO device_push_token(id,version,token,platform,"userId","createdDate","updatedDate") VALUES
 ($1,1,$5,'ios',$4,'2026-01-02T03:04:05Z','2026-02-03T04:05:06Z'),
 ($2,1,$6,'android',$4,'2026-01-02T03:04:05Z','2026-02-03T04:05:06Z'),
 ($3,1,$7,'web',$4,'2026-01-02T03:04:05Z','2026-02-03T04:05:06Z')`, ios, android, unknown, f.users[0].ID, iosEndpoint, androidEndpoint, unknownEndpoint)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	rows, err := f.target.Query(t.Context(), `SELECT p.id,t.name,p.endpoint,p.user_id,p.status,p.keys IS NULL,p.last_active_at,p.created_at
 FROM push_subscription p JOIN attribute_type t ON t.id=p.transport_id WHERE t.options->>'class'='native' ORDER BY t.name`)
	require.NoError(t, err)
	type device struct {
		id               uuid.UUID
		transport, token string
		user             uuid.UUID
		status           string
		noKeys           bool
		active, created  time.Time
	}
	var devices []device
	for rows.Next() {
		var d device
		require.NoError(t, rows.Scan(&d.id, &d.transport, &d.token, &d.user, &d.status, &d.noKeys, &d.active, &d.created))
		devices = append(devices, d)
	}
	require.NoError(t, rows.Err())
	active := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.Len(t, devices, 2)
	for i, want := range []device{
		{id: ios, transport: "transport.apns", token: iosEndpoint},
		{id: android, transport: "transport.fcm", token: androidEndpoint},
	} {
		got := devices[i]
		require.Equal(t, want.id, got.id)
		require.Equal(t, want.transport, got.transport)
		require.Equal(t, want.token, got.token)
		require.Equal(t, f.users[0].ID, got.user)
		require.Equal(t, "active", got.status)
		require.True(t, got.noKeys)
		require.True(t, active.Equal(got.active), got.active)
		require.True(t, created.Equal(got.created), got.created)
	}
	counts := f.report(t)["NOT03"]
	require.EqualValues(t, 3, counts.Read)
	require.EqualValues(t, 2, counts.Written)
	require.EqualValues(t, 1, counts.Skipped)
	require.Equal(t, []uuid.UUID{unknown}, counts.Refusals["unknown_platform"].IDs)
}
