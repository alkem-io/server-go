package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// The engine catalogue declares history and ingest for exactly the routed engines Core sends them to:
// each one is asked a question after an earlier turn and asked to refresh its knowledge.
func TestEngineCatalogueDeclaresWhatCoreSends(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	// The catalogue rows are published as they are stored, on the public configuration and on a contributor's profile.
	type catalogueEngine struct {
		Name         string
		Capabilities struct{ History, Ingest bool }
	}
	rows, err := f.pool.Query(ctx, `SELECT name,capabilities FROM ai_engine WHERE enabled AND subject IS NOT NULL ORDER BY name`)
	require.NoError(t, err)
	engines, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (catalogueEngine, error) {
		var engine catalogueEngine
		var capabilities []byte
		if err := row.Scan(&engine.Name, &capabilities); err != nil {
			return engine, err
		}
		return engine, json.Unmarshal(capabilities, &engine.Capabilities)
	})
	require.NoError(t, err)
	history, ingest := []string{}, []string{}
	for _, engine := range engines {
		t.Run(engine.Name, func(t *testing.T) {
			agent := ingestionAgent(t, f, engine.Name, "owned", nil)

			room := convRoom(t, f.pool, f.member, f.admin, false)
			_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, agent, room)
			require.NoError(t, err)
			convImportedText(t, f.pool, room, f.member, 1, "An earlier turn")
			question := convImportedText(t, f.pool, room, f.member, 2, "The question")
			payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{agent}})
			require.NoError(t, err)
			require.NoError(t, f.services.vcInvocations.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
			input, err := f.services.vcInvocations.Input(ctx, app.VCInvocationRef{InvocationID: app.VCInvocationID(question, agent), MessageID: question})
			require.NoError(t, err)
			require.Equal(t, "The question", input.Message)
			if engine.Capabilities.History {
				require.Equal(t, []app.VCHistoryTurn{{Role: "human", Content: "An earlier turn"}}, input.History,
					"%s declares history and must receive the earlier turn", engine.Name)
			} else {
				require.Empty(t, input.History, "%s receives earlier turns that its capabilities do not declare", engine.Name)
			}

			response := f.graphql(t, ctx, f.admin, refreshKnowledgeMutation, map[string]any{"id": agent})
			var refresh fileAnswer
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &refresh))
			refused := []string{}
			if !engine.Capabilities.Ingest {
				refused = []string{"KNOWLEDGE_REFRESH_UNSUPPORTED_ENGINE"}
			}
			require.Equal(t, refused, refresh.codes(), "capabilities.ingest must say whether %s is admitted for knowledge refresh", engine.Name)
		})
		if engine.Capabilities.History {
			history = append(history, engine.Name)
		}
		if engine.Capabilities.Ingest {
			ingest = append(ingest, engine.Name)
		}
	}
	require.ElementsMatch(t, []string{"expert", "generic", "guidance", "openai-assistant"}, history)
	require.ElementsMatch(t, []string{"expert", "generic", "guidance"}, ingest)
}

// A retired engine stays in the catalogue, disabled and without a route. No contributor can be created on it,
// and one that still names it is neither asked questions nor refreshed.
func TestRetiredEnginesTakeNoContributors(t *testing.T) {
	f, account := contributorWriteFixture(t, 2)
	ctx := t.Context()
	rows, err := f.pool.Query(ctx, `SELECT name FROM ai_engine WHERE NOT enabled AND subject IS NULL ORDER BY name`)
	require.NoError(t, err)
	retired, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"community-manager", "libra-flow"}, retired)
	count := func() (n int) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='virtual_contributor'`, account).Scan(&n))
		return n
	}
	for _, engine := range retired {
		t.Run(engine, func(t *testing.T) {
			before := count()
			input := contributorInput(account, "Retired engine", map[string]any{"engine": engine, "knowledge_source": "none"})
			require.Equal(t, []string{"UNAVAILABLE"}, f.call(t, f.admin, createContributorDocument, input, new(any)))
			require.Equal(t, before, count(), "a refused contributor is not created")

			agent := ingestionAgent(t, f, engine, "owned", nil)
			room := convRoom(t, f.pool, f.member, f.admin, false)
			_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, agent, room)
			require.NoError(t, err)
			question := convImportedText(t, f.pool, room, f.member, 1, "The question")
			payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{agent}})
			require.NoError(t, err)
			require.NoError(t, f.services.vcInvocations.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
			_, err = f.services.vcInvocations.Input(ctx, app.VCInvocationRef{InvocationID: app.VCInvocationID(question, agent), MessageID: question})
			require.ErrorIs(t, err, domain.ErrNotFound, "an engine without a route is never invoked")
			require.Equal(t, []string{"KNOWLEDGE_REFRESH_UNSUPPORTED_ENGINE"}, f.call(t, f.admin, refreshKnowledgeMutation, map[string]any{"id": agent}, new(any)))
		})
	}
}
