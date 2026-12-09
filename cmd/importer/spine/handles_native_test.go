package spine_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/spine"
	"github.com/alkem-io/server-go/internal/testkit"
)

func fixtureUserGraph(t *testing.T, tx pgx.Tx, handle string, actor, account uuid.UUID) {
	t.Helper()
	_, err := tx.Exec(t.Context(), `SELECT create_user_graph($1,$1||'@example.invalid','Fixture','Native',
	 'Fixture Native',p_id=>$2,p_account_id=>$3)`, handle, actor, account)
	require.NoError(t, err)
}

func TestPrepareHandlesNativeFutureParentContextReadOnly(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tx.Rollback(context.WithoutCancel(ctx))) })
	const countSQL = `SELECT (SELECT count(*) FROM entity),(SELECT count(*) FROM entity_marker)`
	var before, after [2]int64
	require.NoError(t, tx.QueryRow(ctx, countSQL).Scan(&before[0], &before[1]))
	var platform uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	root, post := handleIntent(21, "fixture-prepared-root"), handleIntent(20, "memos")
	root.Scope = &platform
	post.EntityType, post.Scope = "post", &root.EntityID
	var present int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM entity WHERE id=ANY($1::uuid[])`,
		[]uuid.UUID{root.EntityID, post.EntityID}).Scan(&present))
	require.Zero(t, present, "both prepared rows are absent before the pre-pass")

	var unknown *bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT handle_allowed('post',$1,handle_candidate('memos',0))`, root.EntityID).Scan(&unknown))
	require.Nil(t, unknown, "the stored-parent-only call cannot know the future parent's type")
	var allowed bool
	var expected string
	require.NoError(t, tx.QueryRow(ctx, `SELECT handle_allowed('post',$1,handle_candidate('memos',0),'space'),handle_candidate('memos',1)`,
		root.EntityID).Scan(&allowed, &expected))
	require.False(t, allowed, "memos is reserved under a space parent")
	plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{post, root})
	require.NoError(t, err)
	require.Len(t, plan.Handles, 2)
	require.Equal(t, post.EntityID, plan.Handles[0].Intent.EntityID, "UUID order still places this child before its parent")
	require.Equal(t, expected, plan.Handles[0].Handle)
	require.Equal(t, root.EntityID, plan.Handles[1].Intent.EntityID)
	require.Equal(t, *root.MintInput, plan.Handles[1].Handle)
	plan, err = spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{post})
	require.ErrorIs(t, err, spine.ErrHandleFactsUnknown, "an absent unprepared parent has no guessed type")
	require.Nil(t, plan)
	require.NoError(t, tx.QueryRow(ctx, countSQL).Scan(&after[0], &after[1]))
	require.Equal(t, before, after, "the READ ONLY transaction permits no target DML")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM entity WHERE id=ANY($1::uuid[])`,
		[]uuid.UUID{root.EntityID, post.EntityID}).Scan(&present))
	require.Zero(t, present)
}

func TestPrepareHandlesNativeReadOnlyAndRefusal(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	countSQL := `SELECT (SELECT count(*) FROM entity),(SELECT count(*) FROM entity_marker)`
	var original [2]int64
	require.NoError(t, pool.QueryRow(ctx, countSQL).Scan(&original[0], &original[1]))
	tx, executor := actorTransaction(t, pool)
	existing, account := uuid.New(), uuid.New()
	_, err := tx.Exec(ctx, `SELECT set_config('app.requester',$1::uuid::text,true),set_write_actor($1)`, executor)
	require.NoError(t, err)
	fixtureUserGraph(t, tx, "fixture-native-occupied", existing, account)
	var before [2]int64
	require.NoError(t, tx.QueryRow(ctx, countSQL).Scan(&before[0], &before[1]))

	var platform uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	nativeIntent := func(n byte, input string) spine.PreparedHandleIntent {
		intent := handleIntent(n, input)
		intent.EntityType, intent.Scope = "user", &platform
		return intent
	}

	t.Run("native display-name derivation", func(t *testing.T) {
		intent := nativeIntent(1, "Fixture Native Display!!")
		second := nativeIntent(10, "Fixture Native Other Display!!")
		var expected string
		require.NoError(t, tx.QueryRow(ctx, `SELECT handle_candidate($1,0)`, *intent.MintInput).Scan(&expected))
		plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{second, intent})
		require.NoError(t, err)
		require.Len(t, plan.Handles, 2)
		require.Equal(t, expected, plan.Handles[0].Handle)
		require.Equal(t, "fixture-native-other-display", plan.Handles[1].Handle)
	})
	t.Run("native disallowed bare and attempt order", func(t *testing.T) {
		intent := nativeIntent(2, "settings")
		var allowed bool
		var expected string
		require.NoError(t, tx.QueryRow(ctx, `SELECT handle_allowed($1::authz_entity_type,$2,handle_candidate($3,0)),handle_candidate($3,1)`,
			intent.EntityType, platform, *intent.MintInput).Scan(&allowed, &expected))
		require.False(t, allowed)
		plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{intent})
		require.NoError(t, err)
		require.Equal(t, expected, plan.Handles[0].Handle)
	})
	t.Run("canonical occupied candidate", func(t *testing.T) {
		intent := nativeIntent(3, "fixture-native-occupied")
		plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{intent})
		require.NoError(t, err)
		require.Equal(t, "fixture-native-occupied-1", plan.Handles[0].Handle)
		intent.EntityID = existing
		plan, err = spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{intent})
		require.NoError(t, err)
		require.Equal(t, "fixture-native-occupied", plan.Handles[0].Handle)
	})
	t.Run("remint planning remains read only", func(t *testing.T) {
		for _, spelling := range []string{"Fixture Invalid!!", "fixture-native-occupied", "settings"} {
			intent := nativeIntent(4, spelling)
			plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{intent})
			require.NoError(t, err)
			require.NotEqual(t, spelling, plan.Handles[0].Handle)
		}
	})
	t.Run("lowest UUID selects duplicate spelling", func(t *testing.T) {
		first, second := nativeIntent(7, "fixture-native-collision"), nativeIntent(8, "fixture-native-collision")
		first.Kind, second.Kind = "space_l0", "space_l0"
		plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{first, second})
		require.NoError(t, err)
		require.Equal(t, first.EntityID, plan.Handles[0].Intent.EntityID)
		require.Equal(t, "fixture-native-collision", plan.Handles[0].Handle)
		require.NotEqual(t, plan.Handles[0].Handle, plan.Handles[1].Handle)
	})
	t.Run("unchanged legacy handle passes", func(t *testing.T) {
		spelling := "fixture-native-stable"
		intent := nativeIntent(6, spelling)
		plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{intent})
		require.NoError(t, err)
		require.Equal(t, spelling, plan.Handles[0].Handle)
	})
	t.Run("same spelling in a different type", func(t *testing.T) {
		intent := nativeIntent(11, "fixture-native-occupied")
		intent.EntityType = "organization"
		plan, err := spine.PrepareHandles(ctx, tx, []spine.PreparedHandleIntent{intent})
		require.NoError(t, err)
		require.Equal(t, "fixture-native-occupied", plan.Handles[0].Handle)
	})

	var after [2]int64
	require.NoError(t, tx.QueryRow(ctx, countSQL).Scan(&after[0], &after[1]))
	require.Equal(t, before, after, "all native reads leave entity/marker counts unchanged")
	require.NoError(t, tx.Rollback(ctx))
	require.NoError(t, pool.QueryRow(ctx, countSQL).Scan(&after[0], &after[1]))
	require.Equal(t, original, after, "every fixture mutation was rolled back")
}
