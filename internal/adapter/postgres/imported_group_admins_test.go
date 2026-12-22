package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestRepairImportedGroupAdmins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	creator, member, departed := creationTestActors(t, pool)
	_, err := pool.Exec(ctx, `INSERT INTO entity_marker(name,entity_id) VALUES('legacy-unrecorded-creator',$1)`, departed)
	require.NoError(t, err)
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	conversations := &app.ConversationService{Rooms: store}

	// The first two rows can share their original timestamp even though Matrix's
	// native stream gave them different positions at import. The nil uuid stands for a sender the import did not resolve.
	fixtures := []struct {
		name      string
		imported  bool
		managed   bool
		authors   []uuid.UUID
		tie       bool
		expired   bool // the first author also holds an admin credential that expired
		wantAdmin []uuid.UUID
	}{
		{name: "earliest", imported: true, authors: []uuid.UUID{member, creator}, wantAdmin: []uuid.UUID{member}},
		{name: "departed", imported: true, authors: []uuid.UUID{departed, member}},
		{name: "tie", imported: true, authors: []uuid.UUID{creator, member}, tie: true},
		{name: "same author tie", imported: true, authors: []uuid.UUID{member, member}, tie: true, wantAdmin: []uuid.UUID{member}},
		{name: "expired admin", imported: true, authors: []uuid.UUID{member, creator}, expired: true, wantAdmin: []uuid.UUID{member}},
		{name: "bot", imported: true, authors: []uuid.UUID{core, member}},
		{name: "unresolved author", imported: true, authors: []uuid.UUID{uuid.Nil, member}},
		{name: "unresolved author tie", imported: true, authors: []uuid.UUID{uuid.Nil, member}, tie: true},
		{name: "empty", imported: true, wantAdmin: []uuid.UUID{creator, member}},
		{name: "already managed", imported: true, managed: true, authors: []uuid.UUID{member}, wantAdmin: []uuid.UUID{creator}},
		{name: "native empty", wantAdmin: []uuid.UUID{creator}},
	}
	rooms := make([]uuid.UUID, len(fixtures))
	for i, fixture := range fixtures {
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, creator), app.CreateConversationInput{
			Name: fixture.name, Invitees: []uuid.UUID{member},
		})
		require.NoError(t, err)
		rooms[i] = room
		if fixture.imported {
			_, err = pool.Exec(ctx, `UPDATE entity SET created_by=(SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-creator') WHERE id=$1`, room)
			require.NoError(t, err)
			if !fixture.managed {
				_, err = pool.Exec(ctx, `UPDATE credential SET role='member' WHERE resource_id=$1 AND role::text='admin'`, room)
				require.NoError(t, err)
			}
		}
		if fixture.expired {
			_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,expires_at) VALUES($1,$2,'admin',now()-interval '1 day')`, member, room)
			require.NoError(t, err)
		}
		for j, author := range fixture.authors {
			offset := j
			if fixture.tie {
				offset = 0
			}
			_, err = pool.Exec(ctx, `
				INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload,created_at)
				SELECT $1,id,NULLIF($2::uuid,'00000000-0000-0000-0000-000000000000'),$3,'{"body":"fixture"}',TIMESTAMPTZ '2000-01-01 00:00:00Z' + $4::integer * INTERVAL '1 second'
				FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text'`, room, author, j+1, offset)
			require.NoError(t, err)
		}
	}
	for i := 0; i < 2; i++ {
		require.NoError(t, store.RepairImportedGroupAdmins(ctx, core, zap.NewNop()))
		for j, fixture := range fixtures {
			var admins []uuid.UUID
			var duplicates int
			err := pool.QueryRow(ctx, `
				SELECT coalesce(array_agg(c.actor_id) FILTER(WHERE c.role::text='admin' AND (c.expires_at IS NULL OR c.expires_at>now())),'{}'),
					count(*) FILTER(WHERE c.role::text='member' AND EXISTS(
						SELECT FROM credential a WHERE a.resource_id=c.resource_id AND a.actor_id=c.actor_id AND a.role::text='admin'))
				FROM credential c WHERE c.resource_id=$1`, rooms[j]).Scan(&admins, &duplicates)
			require.NoError(t, err)
			require.ElementsMatch(t, fixture.wantAdmin, admins, fixture.name)
			require.Zero(t, duplicates, fixture.name)
		}
	}
}

// The sweep's grant promotes a live member and grants no admin to an actor whose member credential is already gone.
// The race it closes (a leave committing after the statement's snapshot) cannot be interleaved here; the statement
// grants only for the member rows its own DELETE removed.
func TestImportedGroupAdminGrantNeedsALiveMember(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	creator, member, _ := creationTestActors(t, pool)
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(conversationCreateActor(ctx, creator),
		app.CreateConversationInput{Name: "departing", Invitees: []uuid.UUID{member}})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE credential SET role='member' WHERE resource_id=$1 AND role::text='admin'`, room)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE resource_id=$1 AND actor_id=$2`, room, member) // the member left
	require.NoError(t, err)
	var granted int64
	require.NoError(t, writeOnly(app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core}), store,
		func(ctx context.Context, bound *BoundStore) (err error) {
			granted, err = bound.q.GrantConversationRole(ctx, sqlc.GrantConversationRoleParams{Role: sqlc.AuthzRelationAdmin,
				RecheckImported: true, Rooms: []uuid.UUID{room, room}, Actors: []uuid.UUID{creator, member}})
			return err
		}))
	require.Equal(t, int64(1), granted)
	var roles []string
	require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(array_agg(actor_id::text||':'||role::text ORDER BY role::text),'{}')
	 FROM credential WHERE resource_id=$1`, room).Scan(&roles))
	require.Equal(t, []string{creator.String() + ":admin"}, roles)
}
