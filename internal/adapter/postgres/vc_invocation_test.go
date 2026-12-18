package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestVCTransitionRollsBackWhenKnownInvocationDisappears(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	transition := sqlc.TransitionVCInvocationParams{
		ID: uuid.New(), Agent: system, Sender: system, Room: system, Account: system, RequestedAt: time.Now(),
		CurrentStatus: "pending", NextStatus: "failed",
	}
	_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,created_at)
	 VALUES($1,$2,$2,'query',$2,$2,$3)`, transition.ID, system, transition.RequestedAt)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM ai_invocation WHERE id=$1`, transition.ID)
	require.NoError(t, err)

	err = writeOnly(ctx, store, func(ctx context.Context, bound *BoundStore) error {
		_, err := transitionVCInvocation(ctx, bound, transition)
		return err
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	var exists bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_invocation WHERE id=$1)`, transition.ID).Scan(&exists))
	require.False(t, exists)
}

func TestVCInvocationEffectiveKnowledge(t *testing.T) {
	selected := uuid.New()
	for _, engine := range []string{"guidance", "expert", "generic", "libra-flow", "openai-assistant"} {
		t.Run(engine, func(t *testing.T) {
			row := sqlc.StartVCInvocationInputRow{Engine: engine, KnowledgeEntityID: &selected,
				Config: []byte(`{}`)}
			input, err := (VCInvocationStore{}).vcInvocationInput(row)
			require.NoError(t, err)
			if engine == "guidance" {
				require.Nil(t, input.KnowledgeID)
				raw, err := json.Marshal(input)
				require.NoError(t, err)
				require.NotContains(t, string(raw), "bodyOfKnowledgeID")
				require.NotContains(t, string(raw), selected.String())
			} else {
				require.Equal(t, &selected, input.KnowledgeID)
			}
			require.Equal(t, &selected, row.KnowledgeEntityID)
		})
	}
}
