package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// A group chat's mention is no push of its own once each chat event is one push (the user, 2027-01-02: '"My
// recommendation: follow everyone else" yes', #450), and a chat's digest is e-mail only. Upgrading ends a group chat's
// mention push and a chat digest's push still queued or to be retried, unsent; a comment's mention push and the chat's
// e-mail stay queued.
func TestUpgradeEndsQueuedChatPushes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	released := fstest.MapFS{}
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	require.NoError(t, err)
	for _, name := range names {
		if strings.HasSuffix(name, "_push_rules_apps_rings.up.sql") {
			break
		}
		body, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		released[name] = &fstest.MapFile{Data: body}
	}
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, released))
	var reader uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph('cutover','cutover@test.invalid','Cut','Over','Cut Over')->>'user_id')::uuid`).Scan(&reader))
	room := func(kind string) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,created_by)
 VALUES('room',(SELECT id FROM entity WHERE entity_type='messaging'),$1) RETURNING id`, reader).Scan(&id))
		_, err := pool.Exec(ctx, `INSERT INTO room(id,kind,state) VALUES($1,$2,'provisioned')`, id, kind)
		require.NoError(t, err)
		return id
	}
	queue := func(room uuid.UUID, purpose, channel string, retry bool) (outbox int64) {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES('chat.message.changed.v1',$1,'{}') RETURNING id`,
			room).Scan(&outbox))
		state, attempts := "sending", 0
		if retry { // a call whose answer was never known, claimed again
			state, attempts = "sent_unknown", 1
		}
		_, err := pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload,state,attempts)
 VALUES($1,$2,$3,'actor',$4,'{"title":"t","body":"b","url":"/"}',$5,$6)`, outbox, purpose, reader, channel, state, attempts)
		require.NoError(t, err)
		return outbox
	}
	group := room("group") // a digest push ends by its purpose, whatever its room
	superseded := map[string]int64{
		"a queued group chat mention push":        queue(group, "mention", "push", false),
		"a group chat mention push to be retried": queue(group, "mention", "push", true),
		"a queued direct chat digest push":        queue(group, "user_conversation_message_direct", "push", false),
		"a group chat digest push to be retried":  queue(group, "user_conversation_message_group", "push", true),
	}
	email := queue(group, "user_conversation_message_group", "email", false)
	comment := queue(room("updates"), "mention", "push", false)

	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	state := func(outbox int64) (state string, outcome *string, payload bool) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT state,outcome,payload IS NOT NULL FROM notification_delivery WHERE outbox_id=$1`,
			outbox).Scan(&state, &outcome, &payload))
		return state, outcome, payload
	}
	for name, outbox := range superseded {
		ended, outcome, payload := state(outbox)
		require.Equal(t, "suppressed", ended, name+" ends unsent")
		require.Equal(t, "superseded", *outcome)
		require.False(t, payload, "with its copy")
	}
	for name, outbox := range map[string]int64{"a comment's mention push": comment, "the group chat's e-mail": email} {
		queued, outcome, payload := state(outbox)
		require.Equal(t, "sending", queued, name+" stays queued")
		require.Nil(t, outcome)
		require.True(t, payload)
	}
}
