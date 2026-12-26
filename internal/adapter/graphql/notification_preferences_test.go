package graphql_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"
)

func TestNotificationPreferencesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newNotificationHTTPFixture(t)
	owner, outsider := f.user(t), f.user(t)
	type channels map[string]map[string]bool
	var viewer struct {
		Actor struct{ NotificationPrefs channels }
	}
	f.request(t, owner, `{viewer{actor{notificationPrefs}}}`, nil).read(t, "viewer", &viewer)
	require.Len(t, viewer.Actor.NotificationPrefs, 41)
	require.True(t, viewer.Actor.NotificationPrefs["membership_requested"]["email"])
	require.True(t, viewer.Actor.NotificationPrefs["organization_message_sender"]["email"])
	require.NotContains(t, viewer.Actor.NotificationPrefs, "signup_welcome")
	require.NotContains(t, viewer.Actor.NotificationPrefs, "space_admin_communication_message_received")
	var outsiderView struct {
		Node *struct{ NotificationPrefs channels }
	}
	f.request(t, outsider, `query($id:UUID!){node(id:$id){... on User{notificationPrefs}}}`, map[string]any{"id": owner}).read(t, "node", &outsiderView.Node)
	if outsiderView.Node != nil {
		require.Empty(t, outsiderView.Node.NotificationPrefs)
	}

	const update = `mutation($actor:UUID!,$value:JSON!){setSettings(id:$actor,namespace:"core",name:"notification_prefs",value:$value){notificationPrefs}}`
	var result struct{ NotificationPrefs channels }
	args := map[string]any{"actor": owner, "value": channels{"membership_requested": {"email": false}}}
	f.request(t, owner, update, args).read(t, "setSettings", &result)
	require.False(t, result.NotificationPrefs["membership_requested"]["email"])
	require.True(t, result.NotificationPrefs["organization_message_sender"]["email"])
	forbidden := f.request(t, outsider, update, args)
	require.Len(t, forbidden.Errors, 1)
	require.Equal(t, "FORBIDDEN", forbidden.Errors[0].Extensions.Code)

	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
VALUES($1,platform_id(),'content-full-access')`, outsider)
	require.NoError(t, err)
	const changeForActor = `mutation($actor:UUID!,$value:JSON!){setSettings(id:$actor,namespace:"core",name:"notification_prefs",value:$value){id}}`
	adminArgs := map[string]any{"actor": owner, "value": channels{"organization_message_sender": {"push": false}}}
	var edited struct{ ID uuid.UUID }
	f.request(t, outsider, changeForActor, adminArgs).read(t, "setSettings", &edited)
	require.Equal(t, owner, edited.ID)
	f.request(t, owner, `{viewer{actor{notificationPrefs}}}`, nil).read(t, "viewer", &viewer)
	require.False(t, viewer.Actor.NotificationPrefs["organization_message_sender"]["push"])
	require.False(t, viewer.Actor.NotificationPrefs["membership_requested"]["email"])

	anonymous := f.request(t, uuid.Nil, update, args)
	require.Len(t, anonymous.Errors, 1)
	require.Equal(t, "FORBIDDEN", anonymous.Errors[0].Extensions.Code)

	args["value"] = channels{"organization_message_sender": {"email": false}, "password_changed": {"email": false}}
	locked := f.request(t, owner, update, args)
	require.Len(t, locked.Errors, 1)
	require.Equal(t, "VALIDATION", locked.Errors[0].Extensions.Code)
	f.request(t, owner, `{viewer{actor{notificationPrefs}}}`, nil).read(t, "viewer", &viewer)
	require.True(t, viewer.Actor.NotificationPrefs["organization_message_sender"]["email"])
	require.False(t, viewer.Actor.NotificationPrefs["organization_message_sender"]["push"])
	args["value"] = channels{"user_conversation_message_direct": {"inapp": true}}
	unsupported := f.request(t, owner, update, args)
	require.Len(t, unsupported.Errors, 1)
	require.Equal(t, "VALIDATION", unsupported.Errors[0].Extensions.Code)
	args["value"] = channels{"tags": {"email": true}} // a core attribute that is no notification purpose
	other := f.request(t, owner, update, args)
	require.Len(t, other.Errors, 1)
	require.Equal(t, "VALIDATION", other.Errors[0].Extensions.Code)
	args["value"] = channels{"membership_requested\x00": {"email": false}} // the names are read in SQL, whose text holds no NUL
	unstorable := f.request(t, owner, update, args)
	require.Len(t, unstorable.Errors, 1)
	require.Equal(t, "VALIDATION", unstorable.Errors[0].Extensions.Code)

	args["value"] = channels{"membership_requested": {"email": true}}
	f.request(t, owner, update, args).read(t, "setSettings", &result)
	require.True(t, result.NotificationPrefs["membership_requested"]["email"])
	require.False(t, result.NotificationPrefs["organization_message_sender"]["push"])
	args["value"] = channels{"organization_message_sender": {"email": false}}
	f.request(t, owner, update, args).read(t, "setSettings", &result)
	require.False(t, result.NotificationPrefs["organization_message_sender"]["push"])
	require.False(t, result.NotificationPrefs["organization_message_sender"]["email"])
	args["value"] = channels{}
	f.request(t, owner, update, args).read(t, "setSettings", &result)
	require.False(t, result.NotificationPrefs["organization_message_sender"]["email"])
	args["value"] = channels{"organization_message_sender": {"email": true, "push": true}}
	f.request(t, owner, update, args).read(t, "setSettings", &result)
	var records int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM notification_preference WHERE user_id=$1`, owner).Scan(&records))
	require.Zero(t, records)
}
