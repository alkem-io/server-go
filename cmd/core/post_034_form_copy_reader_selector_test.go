package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestPost034FormCopyRequiresReaderSelector(t *testing.T) {
	f := newDocumentFixture(t)
	stage := postControlsStage(t, f)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	for _, outer := range []string{"form", "task_board"} {
		t.Run(outer, func(t *testing.T) {
			policy := map[string]any{"read": "own", "who": "members", "accept_new": false, "max_per_contributor": 1,
				"ordinary": map[string]any{"accept_new": false, "max_per_contributor": 2}}
			data := map[string]any{
				"allowed_response_types": []string{"post"},
				"response_policy":        policy,
				"response_defaults": map[string]any{"description": "Private introduction",
					"ordinary":  map[string]any{"description": "Ordinary introduction"},
					"questions": []any{map[string]any{"id": uuid.New(), "prompt": "Synthetic question", "type": "short_text"}}},
			}
			if outer == "task_board" {
				data["board_framing"] = "form"
			}
			sourceID, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint(outer, "Form source "+outer, data, nil))
			require.Empty(t, codes)

			portable := postControlsBlueprint(outer, "Form copy "+outer, data, nil)
			copyPortable := func() (uuid.UUID, error) {
				t.Helper()
				body, err := json.Marshal(portable)
				require.NoError(t, err)
				var id uuid.UUID
				err = f.documents.Tx.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
					id, err = app.CreateSpaceBodyPostInTx(ctx, tx, app.SpaceBodyPostInput{
						Parent: f.space, Stage: stage, Author: f.admin,
						Source: &app.PostTemplateSource{ID: sourceID, Body: body},
					})
					return err
				})
				return id, err
			}
			copyID, err := copyPortable()
			require.NoError(t, err)

			var preserved bool
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT copy.response_policy->'accept_new'='true'
 AND original.response_policy->'accept_new'='false'
 AND copy.response_policy - 'accept_new' = original.response_policy - 'accept_new'
 AND copy.allowed_response_types=original.allowed_response_types
 AND copy.response_defaults #- '{questions,0,id}' = original.response_defaults #- '{questions,0,id}'
 AND NOT EXISTS (SELECT FROM entity_fact f WHERE f.entity_id IN (copy.id,original.id) AND f.fact_id='response_readers')
 FROM post copy, post original WHERE copy.id=$1 AND original.id=$2`, copyID, sourceID).Scan(&preserved))
			require.True(t, preserved)

			childCount := func() int {
				t.Helper()
				var count int
				require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE parent_id=$1`, f.space).Scan(&count))
				return count
			}
			before := childCount()
			delete(policy, "read")
			refused, err := copyPortable()
			require.ErrorIs(t, err, domain.ErrInvalid)
			require.ErrorContains(t, err, "form reader audience")
			require.Equal(t, uuid.Nil, refused)
			require.Equal(t, before, childCount())
		})
	}
}
