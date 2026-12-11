package postgres

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNotificationSettingsPatchOverrides(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	owner, err := testkit.SeedUserGraph(ctx, pool, &user.User{Email: "preference-owner@example.test", FirstName: "Preference", LastName: "Owner"}, "Preference owner")
	require.NoError(t, err)
	other, err := testkit.SeedUserGraph(ctx, pool, &user.User{Email: "preference-other@example.test", FirstName: "Preference", LastName: "Other"}, "Preference other")
	require.NoError(t, err)
	svc := app.SettingsService{Tx: NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())}
	set := func(actor, target uuid.UUID, value string) (uuid.UUID, error) {
		caller := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == uuid.Nil})
		return svc.SetSetting(caller, target, "core", "notification_prefs", json.RawMessage(value))
	}
	type preference struct {
		Purpose            string
		InApp, Email, Push bool
	}
	read := func() []preference {
		rows, err := pool.Query(ctx, `SELECT a.name,p.in_app,p.email,p.push FROM notification_preference p
 JOIN attribute_type a ON a.id=p.purpose_id WHERE p.user_id=$1 ORDER BY a.name`, owner)
		require.NoError(t, err)
		values, err := pgx.CollectRows(rows, pgx.RowToStructByPos[preference])
		require.NoError(t, err)
		return values
	}
	const both = `{"organization_message_sender":{"email":false,"push":false}}`
	id, err := set(owner, owner, both)
	require.NoError(t, err)
	require.Equal(t, owner, id)
	require.Equal(t, []preference{{"organization_message_sender", true, false, false}}, read())

	_, err = set(owner, owner, `{"platform_settings":{"email":true}}`)
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.Equal(t, []preference{{"organization_message_sender", true, false, false}}, read())

	_, err = set(other, owner, `{}`)
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = set(uuid.Nil, owner, `{}`)
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = set(owner, owner, `{"organization_message_sender":{"push":true},"password_changed":{"email":false}}`)
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.Equal(t, []preference{{"organization_message_sender", true, false, false}}, read())

	_, err = set(owner, owner, `{"organization_message_sender":{"email":true,"push":false}}`)
	require.NoError(t, err)
	require.Equal(t, []preference{{"organization_message_sender", true, true, false}}, read())

	_, err = set(owner, owner, `{"organization_message_sender":{"push":true}}`)
	require.NoError(t, err)
	require.Empty(t, read())

	_, err = set(owner, owner, both)
	require.NoError(t, err)
	_, err = set(owner, owner, "")
	require.NoError(t, err)
	require.Equal(t, []preference{{"organization_message_sender", true, false, false}}, read())
	_, err = set(owner, owner, `{"organization_message_sender":{"email":true,"push":true}}`)
	require.NoError(t, err)
	require.Empty(t, read())

	rows, err := pool.Query(ctx, `SELECT name,options FROM attribute_type WHERE namespace='core' AND kind='notification' ORDER BY name`)
	require.NoError(t, err)
	declarations, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Name    string
		Options json.RawMessage
	}])
	require.NoError(t, err)
	require.Greater(t, len(declarations), 1)
	all := make(map[string]map[string]bool, len(declarations))
	var expected []preference
	for _, declaration := range declarations {
		var purpose app.NotificationPurpose
		require.NoError(t, json.Unmarshal(declaration.Options, &purpose))
		channels := make(map[string]bool, len(purpose.Channels))
		hasOverride := false
		for _, channel := range purpose.Channels {
			channels[channel] = purpose.Defaults[channel]
			if !slices.Contains(purpose.Locked, channel) {
				channels[channel] = !channels[channel]
				hasOverride = true
			}
		}
		all[declaration.Name] = channels
		if hasOverride {
			expected = append(expected, preference{declaration.Name, channels["inapp"], channels["email"], channels["push"]})
		}
	}
	fullPatch, err := json.Marshal(all)
	require.NoError(t, err)
	_, err = set(owner, owner, string(fullPatch))
	require.NoError(t, err)
	require.Equal(t, expected, read())

	// Exercise the lookup after the column statistics make PostgreSQL prefer a heap scan.
	_, err = pool.Exec(ctx, `ANALYZE attribute_type (namespace, kind)`)
	require.NoError(t, err)
	_, err = set(owner, owner, both)
	require.NoError(t, err)
}
