package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

func (f *fileFixture) doAnonymous(t *testing.T, query string, variables map[string]any) fileAnswer {
	t.Helper()
	fixture := *f
	fixture.served = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := app.WithActor(req.Context(), app.ActorContext{Anonymous: true})
		f.served.ServeHTTP(w, req.WithContext(ctx))
	})
	return fixture.do(t, entity.AnonymousActorID, query, variables)
}

func TestDashboardActivityPreferenceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	const save = `mutation V2DashboardSaveUserSettings($id: UUID!, $value: JSON!) {
		setSettings(id: $id, namespace: "core", name: "user_settings", value: $value) { id settings }
	}`
	value := map[string]any{"language": "nl", "dashboard": map[string]bool{"activity_view": false}}
	saved := f.do(t, f.admin, save, map[string]any{"id": f.admin, "value": value})
	require.Empty(t, saved.Errors)
	var savedActor struct {
		SetSettings struct {
			ID       uuid.UUID
			Settings map[string]any
		}
	}
	require.NoError(t, json.Unmarshal(saved.Data, &savedActor))
	require.Equal(t, f.admin, savedActor.SetSettings.ID)
	require.Equal(t, "nl", savedActor.SetSettings.Settings["language"])
	require.Equal(t, map[string]any{"activity_view": false}, savedActor.SetSettings.Settings["dashboard"])
	require.Equal(t, true, savedActor.SetSettings.Settings["contribution_roles_publicly_visible"])

	denied := f.do(t, f.member, save, map[string]any{"id": f.admin, "value": map[string]string{"language": "en"}})
	require.Equal(t, []string{"FORBIDDEN"}, denied.codes())
	require.Equal(t, []string{"FORBIDDEN"}, f.doAnonymous(t, save, map[string]any{
		"id": f.admin, "value": map[string]string{"language": "en"},
	}).codes())
	malformed := f.do(t, f.admin, save, map[string]any{"id": f.admin, "value": map[string]any{"dashboard": map[string]string{"activity_view": "off"}}})
	require.Equal(t, []string{"VALIDATION"}, malformed.codes())

	nonActor := f.do(t, f.admin, `mutation($id:UUID!){
		setSettings(id:$id,namespace:"core",name:"space_settings",value:{sort_mode:"custom"}){id}
	}`, map[string]any{"id": f.space})
	require.Equal(t, []string{"VALIDATION"}, nonActor.codes())

	viewed := f.do(t, f.admin, `query DashboardPreference { viewer { actor { id settings } } }`, nil)
	require.Empty(t, viewed.Errors)
	var viewedActor struct {
		Viewer struct {
			Actor struct {
				ID       uuid.UUID
				Settings map[string]any
			}
		}
	}
	require.NoError(t, json.Unmarshal(viewed.Data, &viewedActor))
	require.Equal(t, savedActor.SetSettings, viewedActor.Viewer.Actor)
}

func TestSecondFactorSettingsAndAuditOverHTTP(t *testing.T) {
	t.Parallel()
	var services *app.Services
	var store *postgres.Store
	f := newFileFixture(t, func(svc *app.Services, db *postgres.Store) { services, store = svc, db })
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'settings-admin')`, f.admin)
	var org uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Rule settings organization',
 p_created_by=>$1)->>'organization_id')::uuid`, f.admin).Scan(&org))
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate')`, f.member, org)
	const save = `mutation($id:UUID!,$required:Boolean!){setSecondFactorRequirement(id:$id,required:$required)}`
	vars := func(id uuid.UUID, required bool) map[string]any {
		return map[string]any{"id": id, "required": required}
	}
	require.Equal(t, []string{"FORBIDDEN"}, f.doAnonymous(t, save, vars(entity.PlatformID, true)).codes())
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.outsider, save, vars(entity.PlatformID, true)).codes())
	for _, caller := range []uuid.UUID{f.member, f.outsider} {
		require.Equal(t, []string{"FORBIDDEN"}, f.do(t, caller, save, vars(org, true)).codes())
	}
	require.Equal(t, []string{"VALIDATION"}, f.do(t, f.admin, save, vars(f.admin, true)).codes())

	read := func(id uuid.UUID, name string) (uuid.UUID, json.RawMessage) {
		t.Helper()
		var typ uuid.UUID
		var value json.RawMessage
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT t.id,a.value FROM attribute_type t
 LEFT JOIN entity_attribute a ON a.attribute_type_id=t.id AND a.entity_id=$1 WHERE t.namespace='core' AND t.name=$2`,
			id, name).Scan(&typ, &value))
		return typ, value
	}
	history := func(subject *uuid.UUID, effective, initiator uuid.UUID) []json.RawMessage {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT payload,effective_actor_id,initiator_id FROM audit_entry
 WHERE category='authentication' AND action='configuration_changed' AND outcome='configuration_changed'
   AND subject_id IS NOT DISTINCT FROM $1 ORDER BY created_at,id`, subject)
		require.NoError(t, err)
		defer rows.Close()
		var payloads []json.RawMessage
		for rows.Next() {
			var body json.RawMessage
			var wroteAs, requestedBy uuid.UUID
			require.NoError(t, rows.Scan(&body, &wroteAs, &requestedBy))
			require.Equal(t, effective, wroteAs)
			require.Equal(t, initiator, requestedBy)
			payloads = append(payloads, body)
		}
		require.NoError(t, rows.Err())
		return payloads
	}
	platformType, _ := read(entity.PlatformID, "platform_settings")
	exec(`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 VALUES($1,$2,'{"iframe_allowlist":["https://example.test"],"security":null}',$3)
 ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=EXCLUDED.value`, entity.PlatformID, platformType, f.admin)
	unchanged := f.do(t, f.admin, save, vars(entity.PlatformID, false))
	require.Empty(t, unchanged.Errors, "%v", unchanged.Errors)
	_, initiallyDisabled := read(entity.PlatformID, "platform_settings")
	require.JSONEq(t, `{"iframe_allowlist":["https://example.test"],"security":null}`, string(initiallyDisabled))
	require.Empty(t, history(nil, f.admin, f.admin))

	for _, statement := range []string{"GetSettingType", "DecideAccess", "ReadStoredSetting", "SetEntitySetting", "AppendAuditEntry"} {
		f.faults.fail.Store(&statement)
		refused := f.do(t, f.admin, save, vars(entity.PlatformID, true))
		f.faults.fail.Store(nil)
		require.NotEmpty(t, refused.Errors, statement)
		_, afterFailure := read(entity.PlatformID, "platform_settings")
		require.Equal(t, initiallyDisabled, afterFailure, statement)
		require.Empty(t, history(nil, f.admin, f.admin), statement)
	}

	begin := time.Now().UTC()
	saved := f.do(t, f.admin, save, vars(entity.PlatformID, true))
	require.Empty(t, saved.Errors, "%v", saved.Errors)
	_, enabled := read(entity.PlatformID, "platform_settings")
	var platform struct {
		Security struct {
			Enabled bool      `json:"second_factor_required_for_platform_roles"`
			Since   time.Time `json:"second_factor_required_for_platform_roles_since"`
		} `json:"security"`
	}
	require.NoError(t, json.Unmarshal(enabled, &platform))
	require.True(t, platform.Security.Enabled)
	require.WithinRange(t, platform.Security.Since, begin, time.Now().UTC())
	repeat := f.do(t, f.admin, save, vars(entity.PlatformID, true))
	require.Empty(t, repeat.Errors)
	_, repeated := read(entity.PlatformID, "platform_settings")
	require.Equal(t, enabled, repeated)
	require.Len(t, history(nil, f.admin, f.admin), 1)

	reset := f.do(t, f.admin, save, vars(entity.PlatformID, false))
	require.Empty(t, reset.Errors)
	_, disabled := read(entity.PlatformID, "platform_settings")
	require.JSONEq(t, `{"iframe_allowlist":["https://example.test"],"security":{"second_factor_required_for_platform_roles":false}}`, string(disabled))
	platformAudit := history(nil, f.admin, f.admin)
	require.Len(t, platformAudit, 2)
	var transition struct {
		Scope string
		From  bool
		To    bool
		Since time.Time
	}
	require.NoError(t, json.Unmarshal(platformAudit[1], &transition))
	require.Equal(t, "platform", transition.Scope)
	require.True(t, transition.From)
	require.False(t, transition.To)
	require.Equal(t, platform.Security.Since, transition.Since)

	for _, invalid := range []string{`[]`, `{"security":17}`, `{"security":{"second_factor_required_for_platform_roles":"on"}}`} {
		exec(`UPDATE entity_attribute a SET value=$2::jsonb FROM attribute_type t
 WHERE a.entity_id=$1 AND a.attribute_type_id=t.id AND t.namespace='core' AND t.name='platform_settings'`, entity.PlatformID, invalid)
		require.NotEmpty(t, f.do(t, f.admin, save, vars(entity.PlatformID, true)).Errors)
		require.Len(t, history(nil, f.admin, f.admin), 2)
	}
	exec(`UPDATE entity_attribute SET value='null' WHERE entity_id=$1 AND attribute_type_id=$2`, entity.PlatformID, platformType)
	require.Empty(t, f.do(t, f.admin, save, vars(entity.PlatformID, true)).Errors)
	require.Len(t, history(nil, f.admin, f.admin), 3)

	orgType, initialOrg := read(org, "org_settings")
	require.Empty(t, initialOrg)
	exec(`UPDATE attribute_type SET value_schema=jsonb_set(value_schema,'{properties,security,properties,second_factor_required,default}','true') WHERE id=$1`, orgType)
	coverage, err := store.ReadSecondFactorSettings(ctx, f.member)
	require.NoError(t, err)
	require.Len(t, coverage, 1)
	require.False(t, coverage[0].Platform)
	require.True(t, coverage[0].DefaultRequired)
	require.Empty(t, coverage[0].Value, "the declaration applies without an organization setting row")
	exec(`UPDATE attribute_type SET value_schema=jsonb_set(value_schema,'{properties,security,properties,second_factor_required,default}','false') WHERE id=$1`, orgType)
	exec(`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 VALUES($1,$2,'{"allow_applications":null}',$3)
 ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=EXCLUDED.value`, org, orgType, f.admin)
	organizationLookup := "GetSettingActorType"
	f.faults.fail.Store(&organizationLookup)
	require.NotEmpty(t, f.do(t, f.admin, save, vars(org, true)).Errors)
	f.faults.fail.Store(nil)
	require.Empty(t, history(&org, f.admin, f.admin))
	require.Empty(t, f.do(t, f.admin, save, vars(org, true)).Errors)
	_, orgSetting := read(org, "org_settings")
	require.Contains(t, string(orgSetting), `"allow_applications": null`)
	require.Contains(t, string(orgSetting), `"second_factor_required": true`)
	orgAudit := history(&org, f.admin, f.admin)
	require.Len(t, orgAudit, 1)
	require.Contains(t, string(orgAudit[0]), `"scope": "organization"`)
	services.Settings = nil
	require.Equal(t, []string{"UNAVAILABLE"}, f.do(t, f.admin, save, vars(org, false)).codes())
}

func TestDeclaredConsentSettingsFlipContactVerdictOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	ctx := t.Context()
	var factBacked bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM attribute_type
  WHERE namespace='core' AND name='email_contact' AND authz_fact_name IS NOT NULL)`).Scan(&factBacked))
	const view = `query { viewer { actor { settings } } }`
	const viewWithPlatform = `query { viewer { actor { settings } platformPrivileges } }`
	const save = `mutation($id:UUID!,$value:JSON!){
  setSettings(id:$id,namespace:"core",name:"email_contact",value:$value){id settings}
 }`
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.outsider, save, map[string]any{"id": f.member, "value": true}).codes())
	require.Equal(t, []string{"VALIDATION"}, f.do(t, f.member, save, map[string]any{"id": f.member, "value": "true"}).codes())
	if !factBacked {
		for _, enabled := range []bool{true, false} {
			saved := f.do(t, f.member, save, map[string]any{"id": f.member, "value": enabled})
			require.Empty(t, saved.Errors)
			var stored json.RawMessage
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='email_contact'`, f.member).Scan(&stored))
			var value bool
			require.NoError(t, json.Unmarshal(stored, &value))
			require.Equal(t, enabled, value)
		}
		return
	}
	canSend := func() bool {
		var allowed bool
		require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.outsider.String()); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT COALESCE(bool_or(allowed),false) FROM public.authz_evaluate(
    ARRAY[ROW($1::uuid,'SEND_CONTACT_MESSAGE')::authz_demand],false)`, f.member).Scan(&allowed)
		}))
		return allowed
	}
	before := f.do(t, f.member, view, nil)
	require.Empty(t, before.Errors)
	require.Contains(t, string(before.Data), `"email_contact":false`)
	require.Equal(t, 3, before.Extensions.SQLQueries)
	require.Equal(t, 2, before.Extensions.SQLControls)
	preferences := f.do(t, f.member, `mutation($id:UUID!){
		setSettings(id:$id,namespace:"core",name:"user_settings",value:{language:"en"}){id}
	}`, map[string]any{"id": f.member})
	require.Empty(t, preferences.Errors)
	keyedRead := "ReadActorSettingFacts"
	f.faults.fail.Store(&keyedRead)
	for _, query := range []string{`{viewer {actor {id}}}`, `{viewer {language}}`, `{viewer {homeSpace {id}}}`} {
		omitted := f.do(t, f.member, query, nil)
		require.Empty(t, omitted.Errors, query)
	}
	masked := f.do(t, f.outsider, `query($id:UUID!){node(id:$id){... on User{id settings}}}`, map[string]any{"id": f.member})
	require.Empty(t, masked.Errors)
	require.Contains(t, string(masked.Data), `"settings":null`)
	f.faults.fail.Store(nil)
	require.False(t, canSend())
	for _, enabled := range []bool{true, false} {
		saved := f.do(t, f.member, save, map[string]any{"id": f.member, "value": enabled})
		require.Empty(t, saved.Errors)
		want, err := json.Marshal(enabled)
		require.NoError(t, err)
		consent := `"email_contact":` + string(want)
		require.Contains(t, string(saved.Data), consent)
		fresh := f.do(t, f.member, view, nil)
		require.Empty(t, fresh.Errors)
		require.Contains(t, string(fresh.Data), consent)
		withPlatform := f.do(t, f.member, viewWithPlatform, nil)
		require.Empty(t, withPlatform.Errors)
		require.Contains(t, string(withPlatform.Data), consent)
		require.Equal(t, 3, withPlatform.Extensions.SQLQueries)
		require.Equal(t, 2, withPlatform.Extensions.SQLControls)
		require.Equal(t, enabled, canSend())
		var fact bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (value).boolean_value FROM entity_fact
   WHERE entity_id=$1 AND fact_id='email_contact'`, f.member).Scan(&fact))
		require.Equal(t, enabled, fact)
		public := f.do(t, f.outsider, `query($id:UUID!){node(id:$id){... on User{id settings}}}`, map[string]any{"id": f.member})
		require.Empty(t, public.Errors)
		require.JSONEq(t, `{"node":{"id":"`+f.member.String()+`","settings":null}}`, string(public.Data))
	}
	var duplicate int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='email_contact'`, f.member).Scan(&duplicate))
	require.Zero(t, duplicate)
}

// The chat contact (legacy allowOtherUsersToSendMessages) is core/user_contact, carried by the user's contact fact,
// the one copy: legacy updateUserSettings grants UPDATE on the user (user.resolver.mutations.ts:111-116).
func TestUserContactSettingWritesTheContactFactOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	ctx := t.Context()
	const save = `mutation($id:UUID!,$value:JSON!){
  setSettings(id:$id,namespace:"core",name:"user_contact",value:$value){id}
 }`
	stored := func() (contact string, updated time.Time) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT COALESCE((SELECT (value).string_value FROM entity_fact
   WHERE entity_id=$1 AND fact_id='contact'),''),(SELECT updated_at FROM entity WHERE id=$1)`, f.member).Scan(&contact, &updated))
		return contact, updated
	}
	face := func() string {
		viewed := f.do(t, f.member, `query { viewer { actor { settings } } }`, nil)
		require.Empty(t, viewed.Errors)
		return string(viewed.Data)
	}
	_, before := stored()
	// Unset, the face shows the contact fact's default.
	require.Contains(t, face(), `"user_contact":"any_registered"`)
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.outsider, save, map[string]any{"id": f.member, "value": "nobody"}).codes())
	require.Equal(t, []string{"VALIDATION"}, f.do(t, f.member, save, map[string]any{"id": f.member, "value": "shares_space"}).codes())
	contact, updated := stored()
	require.NotEqual(t, "nobody", contact)
	require.Equal(t, before, updated)
	for _, mode := range []string{"nobody", "any_registered"} {
		saved := f.do(t, f.member, save, map[string]any{"id": f.member, "value": mode})
		require.Empty(t, saved.Errors)
		contact, updated = stored()
		require.Equal(t, mode, contact)
		require.True(t, updated.After(before))
		before = updated
		require.Contains(t, face(), `"user_contact":"`+mode+`"`)
	}
	// Another user reads no settings of the member, the contact included (READ_USER_SETTINGS).
	masked := f.do(t, f.outsider, `query($id:UUID!){node(id:$id){... on User{id settings}}}`, map[string]any{"id": f.member})
	require.Empty(t, masked.Errors)
	require.JSONEq(t, `{"node":{"id":"`+f.member.String()+`","settings":null}}`, string(masked.Data))
	var attributes int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='user_contact'`, f.member).Scan(&attributes))
	require.Zero(t, attributes)
}

// For users, the face folds the fact-backed settings into settings, and the whole object
// written back splits each key to its own setting (schema, privilege, fact) in one transaction; an unchanged key asks
// nothing, a changed one asks its own setting's privilege.
func TestWholeUserSettingsWriteSplitsFactSettingsOverHTTP(t *testing.T) {
	t.Parallel()
	var store *postgres.Store
	f := newFileFixture(t, func(_ *app.Services, db *postgres.Store) { store = db })
	ctx := t.Context()
	const save = `mutation($id:UUID!,$value:JSON!){
  setSettings(id:$id,namespace:"core",name:"user_settings",value:$value){id}
 }`
	state := func() (emailContact bool, contact string, stored map[string]any) {
		var raw []byte
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT
  COALESCE((SELECT (value).boolean_value FROM entity_fact WHERE entity_id=$1 AND fact_id='email_contact'),false),
  COALESCE((SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND fact_id='contact'),''),
  COALESCE((SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
   WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='user_settings'),'{}'::jsonb)`, f.member).Scan(&emailContact, &contact, &raw))
		require.NoError(t, json.Unmarshal(raw, &stored))
		return emailContact, contact, stored
	}
	settingsOf := func(actor uuid.UUID, query string, variables map[string]any) map[string]any {
		read := f.do(t, actor, query, variables)
		require.Empty(t, read.Errors)
		var document struct {
			Viewer struct {
				Actor struct{ Settings map[string]any }
			}
			Node struct{ Settings map[string]any }
		}
		require.NoError(t, json.Unmarshal(read.Data, &document))
		if document.Node.Settings != nil {
			return document.Node.Settings
		}
		return document.Viewer.Actor.Settings
	}
	own := func() map[string]any { return settingsOf(f.member, `query { viewer { actor { settings } } }`, nil) }

	face := own()
	_, _, defaultsOnDisk := state()
	require.Empty(t, defaultsOnDisk)
	require.Equal(t, map[string]any{"activity_view": true}, face["dashboard"])
	require.Equal(t, map[string]any{"auto_redirect": false}, face["home_space"])
	require.Equal(t, map[string]any{"chat_message": true, "in_app": true}, face["notification_sounds"])
	require.NotContains(t, face, "language")
	face["dashboard"] = map[string]bool{"activity_view": false}
	require.Equal(t, false, face["email_contact"])
	face["language"], face["email_contact"], face["user_contact"] = "nl", true, "nobody"
	require.Empty(t, f.do(t, f.member, save, map[string]any{"id": f.member, "value": face}).Errors)
	emailContact, contact, stored := state()
	require.True(t, emailContact)
	require.Equal(t, "nobody", contact)
	require.Equal(t, "nl", stored["language"])
	require.NotContains(t, stored, "email_contact")
	require.NotContains(t, stored, "user_contact")
	require.Equal(t, map[string]any{"activity_view": false}, stored["dashboard"])
	require.NotContains(t, stored, "notification_sounds")

	// A restart loads the changed declaration. The stored dashboard override stays in force.
	_, err := f.pool.Exec(ctx, `UPDATE attribute_type SET value_schema=jsonb_set(value_schema,
 '{properties,notification_sounds,properties,chat_message,default}','false') WHERE namespace='core' AND name='user_settings'`)
	require.NoError(t, err)
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	changed := own()
	require.Equal(t, map[string]any{"chat_message": false, "in_app": true}, changed["notification_sounds"])
	require.Equal(t, map[string]any{"activity_view": false}, changed["dashboard"])

	// The client's round trip: the face, unchanged but for one key, is accepted.
	face = own()
	require.Equal(t, true, face["email_contact"])
	face["language_offer_answered"] = true
	require.Empty(t, f.do(t, f.member, save, map[string]any{"id": f.member, "value": face}).Errors)
	_, _, stored = state()
	require.Equal(t, true, stored["language_offer_answered"])

	// A platform admin holds UPDATE on the member (user_settings' write privilege), not email_contact's own-actor write.
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'content-full-access')`, f.admin)
	require.NoError(t, err)
	theirs := settingsOf(f.admin, `query($id:UUID!){node(id:$id){... on User{settings}}}`, map[string]any{"id": f.member})
	require.Equal(t, true, theirs["email_contact"])
	theirs["language"] = "de"
	theirs["dashboard"] = map[string]bool{"activity_view": true}
	require.Empty(t, f.do(t, f.admin, save, map[string]any{"id": f.member, "value": theirs}).Errors)
	_, _, stored = state()
	require.Equal(t, "de", stored["language"])
	require.NotContains(t, stored, "dashboard", "reset to default removes the override")
	theirs["language"], theirs["email_contact"] = "fr", false
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.admin, save, map[string]any{"id": f.member, "value": theirs}).codes())
	emailContact, _, stored = state()
	require.True(t, emailContact)
	require.Equal(t, "de", stored["language"])
}

func TestImportedSecuritySettingsSurviveActorSettingsWritesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	ctx := t.Context()
	var org uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Security settings',p_created_by=>$1)->>'organization_id')::uuid`, f.admin).Scan(&org))
	insert := func(id uuid.UUID, name, value string) {
		_, err := f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,$3::jsonb,$4 FROM attribute_type WHERE namespace='core' AND name=$2
 ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=EXCLUDED.value`, id, name, value, f.admin)
		require.NoError(t, err)
	}
	read := func(id uuid.UUID, name string) []byte {
		var value []byte
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name=$2`, id, name).Scan(&value))
		return value
	}
	const save = `mutation($id:UUID!,$name:String!,$value:JSON!){
  setSettings(id:$id,namespace:"core",name:$name,value:$value){id}
 }`
	require.Equal(t, []string{"VALIDATION"}, f.do(t, f.admin, save, map[string]any{
		"id": f.admin, "name": "undeclared_fixture", "value": map[string]bool{},
	}).codes())
	require.NotEmpty(t, f.do(t, f.admin, save, map[string]any{
		"id": uuid.New(), "name": "undeclared_fixture", "value": map[string]bool{},
	}).Errors)
	factsLookup := "ReadFactSettings"
	f.faults.fail.Store(&factsLookup)
	require.NotEmpty(t, f.do(t, f.admin, save, map[string]any{
		"id": org, "name": "org_settings", "value": map[string]bool{"allow_applications": true},
	}).Errors)
	f.faults.fail.Store(nil)
	initial := f.do(t, f.admin, save, map[string]any{
		"id": org, "name": "org_settings", "value": map[string]bool{"allow_applications": true},
	})
	require.Empty(t, initial.Errors)
	require.NotContains(t, string(read(org, "org_settings")), `"security"`)
	insert(org, "org_settings", `{"allow_applications":false,"security":null}`)
	const face = `query($id:UUID!,$ids:[UUID!]){
  node(id:$id){... on Organization{settings}}
  actors(filter:{ids:$ids}){edges{node{... on Organization{settings}}}}
 }`
	var result struct {
		Node   struct{ Settings json.RawMessage }
		Actors struct {
			Edges []struct {
				Node struct{ Settings json.RawMessage }
			}
		}
	}
	readback := f.do(t, f.admin, face, map[string]any{"id": org, "ids": []uuid.UUID{org}})
	require.Empty(t, readback.Errors)
	require.NoError(t, json.Unmarshal(readback.Data, &result))
	const defaults = `{"allow_domain_join":false,"allow_applications":false,"contribution_roles_publicly_visible":true,"membership":{"allow_space_invitations":true},"security":{"second_factor_required":false,"second_factor_required_since":null}}`
	require.JSONEq(t, defaults, string(result.Node.Settings))
	require.Len(t, result.Actors.Edges, 1)
	require.JSONEq(t, defaults, string(result.Actors.Edges[0].Node.Settings))
	refused := f.do(t, f.admin, save, map[string]any{
		"id": org, "name": "org_settings", "value": json.RawMessage(`{"security":null}`),
	})
	require.Equal(t, []string{"VALIDATION"}, refused.codes())
	require.JSONEq(t, `{"allow_applications":false,"security":null}`, string(read(org, "org_settings")))
	require.Empty(t, f.do(t, f.admin, save, map[string]any{
		"id": org, "name": "org_settings", "value": map[string]bool{"allow_applications": false},
	}).Errors)
	require.JSONEq(t, `{"allow_applications":false}`, string(read(org, "org_settings")))
	const originalSecurity = `{"second_factor_required":true,"second_factor_required_since":"2026-01-02T03:04:05Z"}`
	insert(org, "org_settings", `{"allow_applications":true,"security":`+originalSecurity+`}`)
	saved := f.do(t, f.admin, save, map[string]any{
		"id": org, "name": "org_settings", "value": map[string]bool{"allow_applications": false},
	})
	require.Empty(t, saved.Errors)
	var stored struct {
		AllowApplications *bool           `json:"allow_applications"`
		Security          json.RawMessage `json:"security"`
	}
	afterSave := read(org, "org_settings")
	require.NoError(t, json.Unmarshal(afterSave, &stored))
	require.NotNil(t, stored.AllowApplications)
	require.False(t, *stored.AllowApplications)
	require.JSONEq(t, originalSecurity, string(stored.Security))
	attempt := f.do(t, f.admin, save, map[string]any{
		"id": org, "name": "org_settings", "value": json.RawMessage(`{"allow_applications":true,"security":{"second_factor_required":false}}`),
	})
	require.Equal(t, []string{"VALIDATION"}, attempt.codes())
	require.Equal(t, afterSave, read(org, "org_settings"))
	readSetting := "ReadStoredSetting"
	f.faults.fail.Store(&readSetting)
	failed := f.do(t, f.admin, save, map[string]any{
		"id": org, "name": "org_settings", "value": map[string]bool{"allow_applications": true},
	})
	f.faults.fail.Store(nil)
	require.NotEmpty(t, failed.Errors)
	require.Equal(t, afterSave, read(org, "org_settings"))

	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'settings-admin')`, f.admin)
	require.NoError(t, err)
	const platform = `{"iframe_allowlist":["https://example.test"],"security":{"second_factor_required_for_platform_roles":true,"second_factor_required_for_platform_roles_since":null}}`
	insert(entity.PlatformID, "platform_settings", platform)
	denied := f.do(t, f.admin, save, map[string]any{
		"id": entity.PlatformID, "name": "platform_settings", "value": json.RawMessage(`{"iframe_allowlist":[]}`),
	})
	require.Equal(t, []string{"NOT_FOUND"}, denied.codes())
	require.JSONEq(t, platform, string(read(entity.PlatformID, "platform_settings")))
}

func TestApplyUsesAndFreezesTheCurrentFormOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	audience := f.do(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space})
	require.Empty(t, audience.Errors)
	const configure = `mutation($id:UUID!,$form:JSON!){
		updateSpace(id:$id,settings:{membership_policy:"applications"},applicationForm:$form){id}
	}`
	form := func(question string) map[string]any {
		return map[string]any{"description": "", "questions": []map[string]any{
			{"question": question, "sort_order": 2, "max_length": 5, "required": true, "explanation": ""},
			{"question": "Optional?", "sort_order": 1, "max_length": 10, "required": false, "explanation": ""},
		}}
	}
	setForm := func(question string) {
		result := f.do(t, f.admin, configure, map[string]any{"id": f.space, "form": form(question)})
		require.Empty(t, result.Errors)
	}
	setForm("Why?")
	const apply = `mutation($actor:UUID!,$target:UUID!,$answers:JSON!){
		apply(actor:$actor,target:$target,answers:$answers){viewer{id} request{id direction answers}}
	}`
	answer := func(question, value string, sortOrder int) map[string]any {
		return map[string]any{"question": question, "value": value, "sort_order": sortOrder}
	}
	submit := func(caller, actor uuid.UUID, answers ...map[string]any) fileAnswer {
		return f.do(t, caller, apply, map[string]any{"actor": actor, "target": f.space, "answers": append([]map[string]any{}, answers...)})
	}

	require.Equal(t, []string{"FORBIDDEN"}, submit(f.member, f.outsider, answer("Why?", "Yes", 2)).codes())
	require.Equal(t, []string{"FORBIDDEN"}, f.doAnonymous(t, apply, map[string]any{
		"actor": f.outsider, "target": f.space, "answers": []map[string]any{answer("Why?", "Yes", 2)},
	}).codes())
	// Legacy uses FORM_ANSWER_REQUIRED for missing answers (callout.form.response.service.spec.ts:259-266).
	missing := submit(f.outsider, f.outsider)
	require.Equal(t, []string{"FORM_ANSWER_REQUIRED"}, missing.codes())
	require.NotContains(t, missing.Errors[0].Message, "applicationForm.questions")
	for _, tc := range []struct {
		path    string
		answers []map[string]any
	}{
		{"answers[0].value", []map[string]any{answer("Why?", "Too long", 2)}},
		{"answers[1].question", []map[string]any{answer("Why?", "Yes", 2), answer("Why?", "Yes", 2)}},
		{"answers[1].question", []map[string]any{answer("Why?", "Yes", 2), answer("Why?", "Yes", 1)}},
	} {
		result := submit(f.outsider, f.outsider, tc.answers...)
		require.Equal(t, []string{"VALIDATION"}, result.codes())
		require.Contains(t, result.Errors[0].Message, tc.path)
	}
	result := submit(f.outsider, f.outsider, answer("Why?", "Yes", 2), answer("Optional?", "Maybe", 1))
	require.Empty(t, result.Errors)
	require.Contains(t, string(result.Data), `"direction":"INBOUND"`)
	require.Equal(t, []string{"CONFLICT"}, submit(f.outsider, f.outsider, answer("Why?", "Yes", 2)).codes())

	setForm("New?")
	var id uuid.UUID
	var snapshot json.RawMessage
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.id,r.answers FROM membership_request r
		JOIN entity e ON e.id=r.id WHERE e.parent_id=$1 AND r.actor_id=$2 AND r.kind='membership_application'`, f.space, f.outsider).Scan(&id, &snapshot))
	require.JSONEq(t, `[{"question":"Optional?","sort_order":1,"value":"Maybe"},{"question":"Why?","sort_order":2,"value":"Yes"}]`, string(snapshot))
	var facts int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE aggregate_id=$1
		AND kind='membership.requested.v1' AND payload->>'request_id'=$2 AND payload->>'direction'='inbound'`, f.space, id.String()).Scan(&facts))
	require.Equal(t, 1, facts)
}

func TestSpaceLinksWriteThroughTheModelOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	const upsert = `mutation($owner:UUID!,$id:UUID,$role:String!,$uri:String!,$title:String,$file:UUID){
		upsertLink(owner:$owner,id:$id,role:$role,uri:$uri,title:$title,file:$file){id entityType}
	}`
	const remove = `mutation($id:UUID!){deleteLink(id:$id){id entityType}}`
	owner := func(id uuid.UUID) uuid.UUID {
		var bucket uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT entity_bucket($1)", id).Scan(&bucket))
		return bucket
	}
	bucket := owner(f.space)
	file := f.upload(t, bucket, f.admin, "image/png", 256, 256)
	const uri = "https://example.test/resource"
	save := func(a uuid.UUID, id *uuid.UUID, role, title string, file *uuid.UUID) fileAnswer {
		return f.do(t, a, upsert, map[string]any{"owner": f.space, "id": id, "role": role, "uri": uri, "title": title, "file": file})
	}
	require.Equal(t, []string{"FORBIDDEN"}, save(f.member, nil, "reference", "Source", nil).codes())
	face := f.do(t, f.outsider, `query($id: UUID!){node(id:$id){id ... on Space{about{displayName}}}}`, map[string]any{"id": f.space})
	require.Empty(t, face.Errors)
	require.JSONEq(t, `{"node":{"id":"`+f.space.String()+`","about":{"displayName":"Files"}}}`, string(face.Data))
	require.Equal(t, []string{"NOT_FOUND"}, save(f.outsider, nil, "reference", "Source", nil).codes(), "a READ_META-only visitor cannot write links")
	require.Equal(t, []string{"FORBIDDEN"}, f.doAnonymous(t, upsert, map[string]any{
		"owner": f.space, "role": "reference", "uri": uri,
	}).codes())
	require.Equal(t, []string{"VALIDATION"}, save(f.admin, nil, "mxc", "Source", nil).codes())
	result := save(f.admin, nil, "reference", "Source", nil)
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{"upsertLink":{"id":"`+f.space.String()+`","entityType":"space"}}`, string(result.Data))
	require.Empty(t, save(f.admin, nil, "guidelines", "Instructions", &file).Errors)

	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM link WHERE owner_entity_id=$1 AND title='Instructions'`, f.space).Scan(&id))
	require.Empty(t, save(f.admin, &id, "guidelines", "Updated instructions", nil).Errors)
	var title string
	var firstLinkFile uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT title,file_id FROM link WHERE id=$1`, id).Scan(&title, &firstLinkFile))
	require.Equal(t, "Updated instructions", title)
	require.NotEqual(t, file, firstLinkFile)
	require.Equal(t, f.fileHash(t, file), f.fileHash(t, firstLinkFile))
	refCount := func(file uuid.UUID) int {
		var count int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$2 AND owner_entity_id=$1`, f.space, file).Scan(&count))
		return count
	}
	require.Equal(t, 1, refCount(firstLinkFile))
	replacement := f.upload(t, bucket, f.admin, "image/png", 256, 256)
	require.Empty(t, save(f.admin, &id, "guidelines", "Updated instructions", &replacement).Errors)
	var linkedFile uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT file_id FROM link WHERE id=$1`, id).Scan(&linkedFile))
	require.NotEqual(t, replacement, linkedFile)
	require.Equal(t, f.fileHash(t, replacement), f.fileHash(t, linkedFile))
	require.Zero(t, refCount(firstLinkFile))
	require.Equal(t, 1, refCount(linkedFile))
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.member, remove, map[string]any{"id": id}).codes())
	require.Equal(t, []string{"NOT_FOUND"}, f.do(t, f.outsider, remove, map[string]any{"id": id}).codes())
	require.Equal(t, []string{"FORBIDDEN"}, f.doAnonymous(t, remove, map[string]any{"id": id}).codes())
	require.Equal(t, 1, refCount(linkedFile))
	result = f.do(t, f.admin, remove, map[string]any{"id": id})
	require.Empty(t, result.Errors)
	require.Zero(t, refCount(linkedFile))
	require.Equal(t, []string{"NOT_FOUND"}, f.do(t, f.admin, remove, map[string]any{"id": id}).codes())
}

func TestLinkedFileUsesStayWithTheirOwnerOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	configureFileApplication(t, f, "Why?")
	application, _ := submitFileApplication(t, f, "First application")
	parentsFile := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.admin, f.space, parentsFile, "attachment", nil))

	write := func(id *uuid.UUID, title string, file *uuid.UUID, uri string) fileAnswer {
		return f.do(t, f.outsider, `mutation($owner:UUID!,$id:UUID,$title:String!,$file:UUID,$uri:String!){
			upsertLink(owner:$owner,id:$id,role:"reference",title:$title,file:$file,uri:$uri){id}
		}`, map[string]any{"owner": application, "id": id, "title": title, "file": file, "uri": uri})
	}
	checkLink := func(title string) (uuid.UUID, uuid.UUID, string) {
		t.Helper()
		var linkID, linked uuid.UUID
		var uri string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id,file_id,uri FROM link WHERE owner_entity_id=$1 AND title=$2`, application, title).
			Scan(&linkID, &linked, &uri))
		return linkID, linked, uri
	}
	parentURI := "/api/files/" + parentsFile.String()
	setApplicationCopyQuota(t, f, true)
	require.Equal(t, []string{"VALIDATION"}, write(nil, "Refused link", &parentsFile, parentURI).codes())
	setApplicationCopyQuota(t, f, false)
	require.Empty(t, write(nil, "New link", nil, parentURI).Errors)
	link, copied, uri := checkLink("New link")
	require.Equal(t, "/api/files/"+copied.String(), uri)
	require.NotEqual(t, parentsFile, copied)
	require.Equal(t, f.fileHash(t, parentsFile), f.fileHash(t, copied))
	assertOnlyFileOwner(t, f, parentsFile, f.space)
	assertOnlyFileOwner(t, f, copied, application)

	secondSource := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.admin, f.space, secondSource, "attachment", nil))
	setApplicationCopyQuota(t, f, true)
	require.Equal(t, []string{"VALIDATION"}, write(&link, "Refused update", &secondSource, parentURI).codes())
	_, stillLinked, _ := checkLink("New link")
	require.Equal(t, copied, stillLinked)
	setApplicationCopyQuota(t, f, false)
	legacyURI := "/api/private/rest/storage/document/" + secondSource.String() + "?download=1#proof"
	require.Empty(t, write(&link, "Changed link", nil, legacyURI).Errors)
	_, replacement, uri := checkLink("Changed link")
	require.Equal(t, "/api/files/"+replacement.String()+"?download=1#proof", uri)
	require.NotEqual(t, secondSource, replacement)
	require.Equal(t, f.fileHash(t, secondSource), f.fileHash(t, replacement))
	assertOnlyFileOwner(t, f, secondSource, f.space)
	assertOnlyFileOwner(t, f, replacement, application)
	oldRef, _ := f.ownerRow(t, application, copied)
	require.False(t, oldRef)
	require.Empty(t, write(nil, "An existing use", &replacement, "/api/files/"+replacement.String()).Errors)
	_, reused, uri := checkLink("An existing use")
	require.Equal(t, "/api/files/"+reused.String(), uri)
	require.Equal(t, replacement, reused)
	assertOnlyFileOwner(t, f, reused, application)

	private := f.upload(t, f.admin, f.admin, "image/png", 400, 400)
	refused := write(nil, "Unreadable", nil, "/api/files/"+private.String())
	require.Equal(t, []string{"VALIDATION"}, refused.codes())
	require.Contains(t, refused.Errors[0].Message, private.String())
	external := "https://external.example" + parentURI
	require.Empty(t, write(nil, "External", nil, external).Errors)
	var savedURI string
	var noFile bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT uri,file_id IS NULL FROM link
 WHERE owner_entity_id=$1 AND title='External'`, application).Scan(&savedURI, &noFile))
	require.True(t, noFile)
	require.Equal(t, external, savedURI)
}

func TestMembershipAnswersKeepTheirOwnFileUsesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	configureFileApplication(t, f, "Why?")
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	router := chi.NewRouter()
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: store}, func(next http.Handler) http.Handler { return next })
	fileRead := func(file, reader uuid.UUID) int {
		t.Helper()
		body, err := json.Marshal(app.FileAuthzCheckRequest{File: file, Actor: &reader})
		require.NoError(t, err)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/authz/file", bytes.NewReader(body)))
		return response.Code
	}
	first, _ := submitFileApplication(t, f, "First application")
	staged := f.upload(t, f.outsider, f.outsider, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.outsider, first, staged, "gallery", nil))
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT file_id FROM gallery_item WHERE owner_entity_id=$1`, first).Scan(&source))
	assertOnlyFileOwner(t, f, source, first)
	require.Equal(t, http.StatusForbidden, fileRead(source, f.member))
	reject := func(id uuid.UUID) {
		t.Helper()
		response := f.do(t, f.admin, `mutation($id:UUID!){respondToRequest(id:$id,event:"REJECT"){request{id}}}`, map[string]any{"id": id})
		require.Empty(t, response.Errors)
	}
	reject(first)
	answerURI := "/api/files/" + source.String()
	setApplicationCopyQuota(t, f, true)
	require.Equal(t, []string{"VALIDATION"}, applyWithFileAnswer(t, f, "Why?", answerURI).codes())
	setApplicationCopyQuota(t, f, false)
	failedWrite := "SaveMembershipRequestText"
	f.faults.fail.Store(&failedWrite)
	failed := applyWithFileAnswer(t, f, "Why?", answerURI)
	f.faults.fail.Store(nil)
	require.NotEmpty(t, failed.Errors, "a failed answer rewrite rolls back the application")
	second, answer := submitFileApplication(t, f, answerURI)
	copyID, err := uuid.Parse(strings.TrimPrefix(answer, "/api/files/"))
	require.NoError(t, err)
	require.NotEqual(t, source, copyID)
	require.Equal(t, f.fileHash(t, source), f.fileHash(t, copyID))
	assertOnlyFileOwner(t, f, source, first)
	assertOnlyFileOwner(t, f, copyID, second)
	require.Equal(t, http.StatusOK, fileRead(copyID, f.outsider), "the applicant can read the answer file")
	require.Equal(t, http.StatusOK, fileRead(copyID, f.admin), "the application reviewer can read the answer file")
	require.Equal(t, http.StatusForbidden, fileRead(copyID, f.member), "space membership does not expose application answers")

	linked := f.do(t, f.outsider, `mutation($owner:UUID!,$file:UUID!,$uri:String!){
		upsertLink(owner:$owner,role:"reference",title:"Answer reference",file:$file,uri:$uri){id}
	}`, map[string]any{"owner": second, "file": copyID, "uri": answer})
	require.Empty(t, linked.Errors)
	var link, linkFile uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id,file_id FROM link WHERE owner_entity_id=$1 AND title='Answer reference'`, second).
		Scan(&link, &linkFile))
	require.Equal(t, copyID, linkFile, "another reference by the same request reuses its file")
	removed := f.do(t, f.outsider, `mutation($id:UUID!){deleteLink(id:$id){id}}`, map[string]any{"id": link})
	require.Empty(t, removed.Errors)
	assertOnlyFileOwner(t, f, copyID, second)
	require.Equal(t, http.StatusOK, fileRead(copyID, f.admin), "deleting the link preserves the saved answer's use")

	reject(second)
	third, thirdAnswer := submitFileApplication(t, f, answer)
	thirdFile, err := uuid.Parse(strings.TrimPrefix(thirdAnswer, "/api/files/"))
	require.NoError(t, err)
	require.NotEqual(t, copyID, thirdFile)
	require.Equal(t, f.fileHash(t, copyID), f.fileHash(t, thirdFile))
	assertOnlyFileOwner(t, f, copyID, second)
	assertOnlyFileOwner(t, f, thirdFile, third)
}

func TestMembershipQuestionSnapshotsOwnTheirFilesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	source := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.admin, f.space, source, "attachment", nil))
	configureFileApplication(t, f, "Explain /api/files/"+source.String())
	var question string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT a.value#>>'{questions,0,question}' FROM entity_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='application_form'`, f.space).Scan(&question))
	require.Contains(t, question, "/api/files/")

	setApplicationCopyQuota(t, f, true)
	response := applyWithFileAnswer(t, f, question, "Plain text answer")
	require.Equal(t, []string{"VALIDATION"}, response.codes(), "the question copy is charged to the request's bucket")
	setApplicationCopyQuota(t, f, false)
	require.Empty(t, applyWithFileAnswer(t, f, question, "Plain text answer").Errors)
	var stored []byte
	var request, copied uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.answers, r.id, f.id
 FROM membership_request r JOIN file f ON f.owner_entity_id=r.id WHERE r.actor_id=$1`, f.outsider).Scan(&stored, &request, &copied))
	require.NotEqual(t, source, copied)
	require.Equal(t, f.fileHash(t, source), f.fileHash(t, copied))
	assertOnlyFileOwner(t, f, copied, request)
	expected, err := json.Marshal([]map[string]any{{"question": "Explain /api/files/" + copied.String(), "sort_order": 1, "value": "Plain text answer"}})
	require.NoError(t, err)
	require.JSONEq(t, string(expected), string(stored))
}

func setApplicationCopyQuota(t *testing.T, f *fileFixture, full bool) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=CASE WHEN $2 THEN 0 ELSE NULL END WHERE entity_id=$1`, f.space, full)
	require.NoError(t, err)
}

func configureFileApplication(t *testing.T, f *fileFixture, question string) {
	t.Helper()
	response := f.do(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space})
	require.Empty(t, response.Errors)
	response = f.do(t, f.admin, `mutation($id:UUID!,$form:JSON!){
		updateSpace(id:$id,settings:{membership_policy:"applications"},applicationForm:$form){id}
	}`, map[string]any{"id": f.space, "form": map[string]any{"description": "", "questions": []map[string]any{
		{"question": question, "sort_order": 1, "max_length": 250, "required": true, "explanation": ""},
	}}})
	require.Empty(t, response.Errors)
}

func applyWithFileAnswer(t *testing.T, f *fileFixture, question, value string) fileAnswer {
	t.Helper()
	return f.do(t, f.outsider, `mutation($actor:UUID!,$target:UUID!,$answers:JSON!){
		apply(actor:$actor,target:$target,answers:$answers){request{id answers}}
	}`, map[string]any{"actor": f.outsider, "target": f.space,
		"answers": []map[string]any{{"question": question, "value": value, "sort_order": 1}}})
}

func submitFileApplication(t *testing.T, f *fileFixture, value string) (uuid.UUID, string) {
	t.Helper()
	response := applyWithFileAnswer(t, f, "Why?", value)
	require.Empty(t, response.Errors)
	var result struct {
		Apply struct {
			Request struct {
				ID      uuid.UUID
				Answers []struct{ Value string }
			}
		}
	}
	require.NoError(t, json.Unmarshal(response.Data, &result))
	request := result.Apply.Request
	require.NotEqual(t, uuid.Nil, request.ID)
	require.Len(t, request.Answers, 1)
	var stored string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT answers#>>'{0,value}' FROM membership_request WHERE id=$1`, request.ID).Scan(&stored))
	require.Equal(t, stored, request.Answers[0].Value)
	return request.ID, stored
}

func assertOnlyFileOwner(t *testing.T, f *fileFixture, file, owner uuid.UUID) {
	t.Helper()
	var actual uuid.UUID
	var owners int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(owner_entity_id),min(owner_entity_id::text)::uuid FROM file WHERE id=$1`, file).
		Scan(&owners, &actual))
	require.Equal(t, 1, owners)
	require.Equal(t, owner, actual)
}
