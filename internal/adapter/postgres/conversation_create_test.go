package postgres

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestConversationCreationCommitsCanonicalPairAndRoles(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	conversations := &app.ConversationService{Rooms: store}
	creator, recipient, member := creationTestActors(t, pool)
	ctx := conversationCreateActor(t.Context(), creator)
	direct, err := conversations.CreateConversation(ctx, app.CreateConversationInput{
		Direct: true, Invitees: []uuid.UUID{recipient}, Name: "Must not persist",
	})
	require.NoError(t, err)
	require.False(t, direct == uuid.Nil)

	var parent string
	var pair, profileless bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT parent.entity_type::text, r.pair_key = conversation_pair($2, $3),
 NOT EXISTS(SELECT FROM profile p WHERE p.entity_id=r.id)
 FROM room r JOIN entity e ON e.id=r.id JOIN entity parent ON parent.id=e.parent_id WHERE r.id=$1`,
		direct, creator, recipient).Scan(&parent, &pair, &profileless))
	require.Equal(t, "messaging", parent)
	require.True(t, pair)
	require.True(t, profileless)

	assertConversationRole(t, pool, direct, creator, "admin")
	assertConversationRole(t, pool, direct, recipient, "admin")

	before := conversationEntityCount(t, pool)
	duplicate, err := conversations.CreateConversation(conversationCreateActor(t.Context(), recipient),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{creator}})
	require.ErrorIs(t, err, domain.ErrConflict)
	require.Equal(t, uuid.Nil, duplicate)
	require.Equal(t, before, conversationEntityCount(t, pool), "failed pair insert must roll back its entity")

	group, err := conversations.CreateConversation(ctx, app.CreateConversationInput{
		Invitees: []uuid.UUID{recipient, member}, Name: " Project room ", Topic: "Decisions",
	})
	require.NoError(t, err)
	assertConversationRole(t, pool, group, creator, "admin")
	assertConversationRole(t, pool, group, recipient, "member")
	assertConversationRole(t, pool, group, member, "member")
	var name, topic string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT display_name, tagline FROM profile WHERE entity_id=$1`, group).Scan(&name, &topic))
	require.Equal(t, "Project room", name)
	require.Equal(t, "Decisions", topic)

	unnamed, err := conversations.CreateConversation(ctx, app.CreateConversationInput{
		Invitees: []uuid.UUID{recipient, member},
	})
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM profile WHERE entity_id=$1)`, unnamed).Scan(&profileless))
	require.True(t, profileless)
	topical, err := conversations.CreateConversation(ctx, app.CreateConversationInput{
		Invitees: []uuid.UUID{recipient, member}, Name: "  ", Topic: "Unnamed decisions",
	})
	require.NoError(t, err, "a group's topic needs no name")
	var storedName *string
	require.NoError(t, pool.QueryRow(ctx, `SELECT display_name, tagline FROM profile WHERE entity_id=$1`, topical).Scan(&storedName, &topic))
	require.Nil(t, storedName)
	require.Equal(t, "Unnamed decisions", topic)
	read, err := store.Profiles().FindByEntityID(ctx, topical)
	require.NoError(t, err, "an unnamed room's profile reads")
	require.Equal(t, "", read.DisplayName)
	require.Equal(t, &topic, read.Tagline)

	for viewer, peer := range map[uuid.UUID]uuid.UUID{creator: recipient, recipient: creator} {
		page, err := store.ReadConversationSync(conversationCreateActor(t.Context(), viewer), app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}})
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(page.Rooms, func(room app.ConversationSyncRoom) bool {
			return room.ID == direct && room.DirectPeer == peer && room.State.Name == ""
		}), "direct pair projects the opposite actor for each participant")
		require.True(t, slices.ContainsFunc(page.Rooms, func(room app.ConversationSyncRoom) bool {
			return room.ID == group && room.DirectPeer == uuid.Nil && room.State.Name == name
		}), "named group projects as a group")
		at := slices.IndexFunc(page.Rooms, func(room app.ConversationSyncRoom) bool { return room.ID == topical })
		require.GreaterOrEqual(t, at, 0)
		require.Equal(t, "", page.Rooms[at].State.Name)
		require.Equal(t, topic, page.Rooms[at].State.Topic)
		var heroes []uuid.UUID
		for _, hero := range page.Rooms[at].Heroes {
			heroes = append(heroes, hero.ActorID)
		}
		require.ElementsMatch(t, slices.DeleteFunc([]uuid.UUID{creator, recipient, member}, func(id uuid.UUID) bool { return id == viewer }),
			heroes, "an unnamed group is named after the other members")
	}
}

func TestConversationCreationFactoryStillRequiresUserProfile(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	creator, _, _ := creationTestActors(t, pool)
	refused := func(statement string, args ...any) *pgconn.PgError {
		t.Helper()
		err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), statement, args...)
			return err
		})
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		return pgErr
	}
	// Only a room may have no name.
	pgErr := refused(`SELECT create_entity_with_profile('user', platform_id(), $1, NULL, p_tagline => 'Tagline', p_created_by => $2)`,
		"missing-profile-"+uuid.NewString(), creator)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "ck_profile_display_name_required", pgErr.ConstraintName)
	// A profile's entity type is its entity's.
	pgErr = refused(`UPDATE profile SET entity_type='room',display_name=NULL,updated_at=now() WHERE entity_id=$1`, creator)
	require.Equal(t, "23503", pgErr.Code)
	require.Equal(t, "profile_entity_id_entity_type_fkey", pgErr.ConstraintName)
}

func TestConversationCreationAllowsOneDirectRoomPerPair(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	conversations := &app.ConversationService{Rooms: store}
	alice, bob, _ := creationTestActors(t, pool)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wait sync.WaitGroup
	for _, pair := range [][2]uuid.UUID{{alice, bob}, {bob, alice}} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, err := conversations.CreateConversation(conversationCreateActor(t.Context(), pair[0]),
				app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{pair[1]}})
			errs <- err
		}()
	}
	close(start)
	wait.Wait()
	close(errs)
	var created, conflicts int
	for err := range errs {
		if err == nil {
			created++
		} else {
			require.ErrorIs(t, err, domain.ErrConflict)
			conflicts++
		}
	}
	require.Equal(t, 1, created)
	require.Equal(t, 1, conflicts)
	var pairs, roles int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(DISTINCT r.id), count(c.id) FROM room r
 JOIN credential c ON c.resource_id=r.id WHERE r.pair_key=conversation_pair($1,$2)`, alice, bob).Scan(&pairs, &roles))
	require.Equal(t, 1, pairs)
	require.Equal(t, 2, roles)
}

func TestConversationCreationDenialLeavesNoRoom(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	conversations := &app.ConversationService{Rooms: store}
	creator, recipient, _ := creationTestActors(t, pool)
	ctx := conversationCreateActor(t.Context(), creator)
	before := conversationEntityCount(t, pool)
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES ($1,'user','contact',ROW('string',NULL,NULL,'nobody')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, recipient)
		return err
	}))
	_, err := conversations.CreateConversation(ctx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{recipient}})
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = conversations.CreateConversation(ctx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{uuid.New()}})
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = conversations.CreateConversation(t.Context(), app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{recipient}})
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Equal(t, before, conversationEntityCount(t, pool))
}

func formationActorFixture(ctx context.Context, tx pgx.Tx) (uuid.UUID, error) {
	handle := "conversation-" + uuid.NewString()
	var actor uuid.UUID
	err := tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Conversation','Member','Conversation Member')->>'user_id')::uuid`,
		handle, handle+"@example.test").Scan(&actor)
	return actor, err
}

func creationTestActors(t *testing.T, pool *pgxpool.Pool) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	var actors [3]uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for i := range actors {
			id, err := formationActorFixture(t.Context(), tx)
			if err != nil {
				return err
			}
			actors[i] = id
			if _, err := tx.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES ($1,'user','contact',ROW('string',NULL,NULL,'any_registered')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, id); err != nil {
				return err
			}
		}
		return nil
	}))
	return actors[0], actors[1], actors[2]
}

func conversationCreateActor(ctx context.Context, id uuid.UUID) context.Context {
	ctx = app.WithActor(ctx, app.ActorContext{Requester: id, Effective: id})
	return app.WithMessageIdentity(ctx, app.MessageIdentity{
		DeviceID: uuid.NewString(), Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession,
	})
}

func assertConversationRole(t *testing.T, pool *pgxpool.Pool, room, actor uuid.UUID, want string) {
	t.Helper()
	var role string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT role::text FROM credential WHERE resource_id=$1 AND actor_id=$2`,
		room, actor).Scan(&role))
	require.Equal(t, want, role)
}

func conversationEntityCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM entity e JOIN entity p ON p.id=e.parent_id
 WHERE e.entity_type='room' AND p.entity_type='messaging'`).Scan(&count))
	return count
}
