package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// An actor face removes only masked reference leaves, refuses malformed settings, and applies its declared preference policy.
func TestActorFaceValuesMaskLeavesAndFailClosed(t *testing.T) {
	t.Parallel()
	id, ref, created := uuid.New(), "actor", time.Now()
	row := func(settings string, masked ...string) sqlc.ReadSubtreePageRow {
		r := sqlc.ReadSubtreePageRow{ID: &id, Ref: &ref, CreatedAt: &created, AllowedFields: []string{"settings", "notificationPrefs"}, MaskedLeaves: masked}
		if settings != "" {
			r.Settings = []byte(settings)
		}
		return r
	}
	fields := []string{"settings", "notificationPrefs"}
	h, err := subtreeHeader(row(`{"language":"nl","home_space":{"id":"x","auto_redirect":true}}`, "home_space.id"), fields, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"language": "nl", "home_space": map[string]any{"auto_redirect": true}}, h.Details.Settings)
	purpose := app.NotificationPurpose{ID: uuid.New(), Name: "p", Channels: []string{"inapp", "email", "push"},
		Locked: []string{"push"}, Defaults: map[string]bool{"inapp": true, "email": true, "push": false}}
	store := &Store{registry: RegistryData{notificationPurposes: []app.NotificationPurpose{purpose}}}
	store.foldPageFields(h, []metaValue{{carrier: "notification_preference", item: &purpose.ID, flags: []bool{true, false, true}}}, app.BootDocument{h.ID: h})
	require.Equal(t, map[string]any{"p": map[string]any{"inapp": true, "email": false}}, h.Details.NotificationPrefs)
	h, err = subtreeHeader(row(`{"language":"nl","home_space":"x"}`, "home_space.id"), fields, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"language": "nl", "home_space": "x"}, h.Details.Settings, "no object at the path: nothing to remove")
	_, err = subtreeHeader(row(`"not an object"`), fields, nil)
	require.Error(t, err)
}
