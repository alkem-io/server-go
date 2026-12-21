package postgres

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type profileTrace struct {
	mu    sync.Mutex
	names []string
}

func (p *profileTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !IsTransactionControl(data.SQL) {
		p.mu.Lock()
		p.names = append(p.names, pgscope.StatementName(data.SQL))
		p.mu.Unlock()
	}
	return ctx
}

func (p *profileTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The Matrix sync profiles are the viewer's actor faces from the one page statement (no boot header read): display
// name and the avatar's mxc locator; an unknown id or a non-actor has no face; another viewer is refused.
func TestNativeSyncProfilesReadTheActorFace(t *testing.T) {
	t.Parallel()
	ctx, owner, _, first, _ := captureFixture(t)
	var other, platform, parked uuid.UUID
	locator := uuid.Must(uuid.NewV7())
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Other','Member','Other member')->>'user_id')::uuid`,
		uuid.NewString()+"@example.test").Scan(&other))
	require.NoError(t, tx.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	// A parked user (identity_capture_test's stored shape): no viewer holds READ or READ_META on it as seeded, so no face.
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('user',platform_id(),NULL,'Own parked name',p_id=>$1,p_created_by=>$1)`,
		uuid.Must(uuid.NewV7())).Scan(&parked))
	_, err = tx.Exec(ctx, `INSERT INTO "user"(id,email,status) VALUES($1,$2,'active')`, parked, uuid.NewString()+"@example.test")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
 SELECT u.id,'user','kept',now(),$2,(to_jsonb(u)-ARRAY['id','verified_by'])||jsonb_build_object('handle',e.handle) FROM "user" u JOIN entity e ON e.id=u.id WHERE u.id=$1`, parked, captureCore)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE entity SET entity_type='parked_actor' WHERE id=$1`, parked)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `DELETE FROM "user" WHERE id=$1`, parked)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	// The avatar's file, reference and mxc locator rows only; the file subsystem's triggers are not under test.
	avatar, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = avatar.Rollback(ctx) }()
	file := uuid.Must(uuid.NewV7())
	_, err = avatar.Exec(ctx, `SET LOCAL session_replication_role=replica`)
	require.NoError(t, err)
	_, err = avatar.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata)
 VALUES($1,uuidv7(),'\x00','image/png',1,'avatar.png','{"format":"png","format_version":1}')`, file)
	require.NoError(t, err)
	if _, err = avatar.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, other, file); err == nil {
		_, err = avatar.Exec(ctx, `UPDATE profile SET avatar_file_id=$2,avatar_alt='Other member avatar' WHERE entity_id=$1`, other, file)
	}
	require.NoError(t, err)
	_, err = avatar.Exec(ctx, `INSERT INTO link(id,owner_entity_id,role,file_id,uri)
 VALUES($1,$2,public.link_protocol_role('mxc_avatar'),$3,$4)`, locator, other, file, "mxc://platform.test/"+locator.String())
	require.NoError(t, err)
	require.NoError(t, avatar.Commit(ctx))

	trace := &profileTrace{}
	configuration := owner.Config().Copy()
	configuration.ConnConfig.Tracer = trace
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer runtime.Close()
	profiles := registeredStore(t, pgscope.New(runtime)).NativeSyncProfiles()
	viewer := app.WithActor(t.Context(), app.ActorContext{Requester: first.ActorID, Effective: first.ActorID})
	faces, err := profiles.Profiles(viewer, first.ActorID, []uuid.UUID{first.ActorID, other, parked, platform, uuid.New()})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]app.SyncProfile{first.ActorID: {DisplayName: "Capture fixture"},
		other: {DisplayName: "Other member", AvatarLocatorID: &locator}}, faces, "a parked actor has no face: as seeded no viewer holds READ or READ_META on it")
	require.Equal(t, []string{"ReadSubtreePage"}, trace.names[len(trace.names)-1:], "one page statement")
	require.NotContains(t, trace.names, "BootHeaders")
	t.Logf("sync profiles statements: %v", trace.names)

	empty, err := profiles.Profiles(viewer, first.ActorID, nil)
	require.NoError(t, err)
	require.Empty(t, empty)
	_, err = profiles.Profiles(viewer, other, []uuid.UUID{other})
	require.ErrorIs(t, err, domain.ErrForbidden)
}
