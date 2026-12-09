package scope_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

func testCopyPlanCodec(t *testing.T, ctx context.Context, configuration *pgxpool.Config, actor uuid.UUID) {
	t.Helper()
	coldConfig := configuration.Copy()
	trace := &codecQueries{}
	coldConfig.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, coldConfig)
	require.NoError(t, err)
	defer pool.Close()
	plan := copyPlanTransportFixture(actor)
	var unregistered app.CopyPlan
	err = pool.QueryRow(ctx, "SELECT $1::public.authz_copy_plan", plan).Scan(&unregistered)
	require.ErrorContains(t, err, "cannot find encode plan")
	source := scope.New(pool)
	for range 2 {
		require.NoError(t, source.Write(ctx, 5*time.Second, func(ctx context.Context, view *scope.View) error {
			return view.WithSavepoint(ctx, func(ctx context.Context, child *scope.View) error {
				var got app.CopyPlan
				err := child.QueryRow(ctx, "SELECT $1::public.authz_copy_plan", plan).Scan(&got)
				require.NoError(t, err)
				require.JSONEq(t, string(plan.Blueprint), string(got.Blueprint))
				got.Blueprint = plan.Blueprint
				require.Equal(t, plan, got)
				return nil
			})
		}))
	}
	t.Run("nullable account and empty versus null arrays survive reads", func(t *testing.T) {
		for _, empty := range []bool{true, false} {
			input := app.CopyPlan{Parent: actor, Mode: app.CopyModeCreate, Operation: "CREATE",
				OperationResource: actor, Requester: actor, Effective: actor}
			if empty {
				input.Nodes, input.ChoiceSets, input.Choices = []app.CopyPlanNode{}, []app.CopyPlanChoiceSet{}, []app.CopyPlanChoice{}
				input.Labels, input.Files = []app.CopyPlanLabel{}, []app.CopyPlanFile{}
			}
			require.NoError(t, source.Read(ctx, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
				var got app.CopyPlan
				err := view.QueryRow(ctx, "SELECT $1::public.authz_copy_plan", input).Scan(&got)
				require.NoError(t, err)
				require.Equal(t, input, got)
				return nil
			}))
		}
	})
	t.Run("unknown top level and nested enum values retain postgres refusal", func(t *testing.T) {
		invalidMode := copyPlanTransportFixture(actor)
		invalidMode.Mode = "undeclared"
		invalidNode := copyPlanTransportFixture(actor)
		invalidNode.Nodes[1].Mode = "undeclared"
		for _, input := range []app.CopyPlan{invalidMode, invalidNode} {
			err := source.Write(ctx, 5*time.Second, func(ctx context.Context, view *scope.View) error {
				_, err := view.Exec(ctx, "SELECT $1::public.authz_copy_plan", input)
				return err
			})
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "22P02", pgErr.Code)
		}
	})
	require.EqualValues(t, 1, trace.loads.Load())
}

// Deliberately only a transport value: no expander or completeness claim.
func copyPlanTransportFixture(actor uuid.UUID) app.CopyPlan {
	account, node, bucket, set, choice, attribute, source, fileID :=
		uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	return app.CopyPlan{
		Parent: actor, Account: &account, Mode: app.CopyModeCopy, Operation: "CREATE",
		OperationResource: actor, Requester: actor, Effective: actor,
		Blueprint: []byte(`{"nodes": [], "title": "typed plan"}`),
		Nodes: []app.CopyPlanNode{
			{Key: "new", ID: node, Mode: app.CopyNodeNew, EntityType: "post", Kind: "post", Parent: actor, Bucket: bucket},
			{Key: "adopt", ID: source, Mode: app.CopyNodeAdopt, EntityType: "post", Kind: "post", Parent: node, Bucket: bucket},
		},
		ChoiceSets: []app.CopyPlanChoiceSet{{Key: "set", ID: set, Owner: node, AttributeType: attribute}},
		Choices:    []app.CopyPlanChoice{{Key: "choice", ID: choice, ChoiceSet: set}},
		Labels:     []app.CopyPlanLabel{{Position: 2, Owner: node, ChoiceSet: set, Value: choice}, {Position: 1, Owner: source, ChoiceSet: set, Value: choice}},
		Files:      []app.CopyPlanFile{{Bucket: bucket, Digest: []byte{0, 255, 1}, SourceFile: source, FileID: fileID}},
	}
}
