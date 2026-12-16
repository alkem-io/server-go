package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestPostTemplateExportRestoresFormReaderPolicy(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	actor := createTestUser(t, ctx, pool, "form-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actor.UserID, Effective: actor.UserID})
	var template, body uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',platform_id(),NULL,'Form template',
NULL,NULL,$1,p_detail=>'{"kind":"post"}')`, actor.UserID).Scan(&template))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_entity_with_profile('post',$1,NULL,'Form body',
NULL,NULL,$2,p_detail=>'{"content_kind":"form","response_policy":{"accept_new":true}}')`, template, actor.UserID).Scan(&body))

	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	for _, sample := range []struct{ stored, exported string }{{"", "own"}, {"admin", "admins"}, {"member", "all"}} {
		want := map[string]any{"accept_new": true, "read": sample.exported}
		require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
			repo := tx.(app.PostFactoryTx).PostCreation()
			require.NoError(t, repo.ReaderAudience(ctx, body, sample.stored))
			source, err := repo.TemplateBody(ctx, &template, nil, false)
			require.NoError(t, err)
			var blueprint struct {
				Nodes []struct {
					Data struct {
						ResponsePolicy map[string]any `json:"response_policy"`
					}
				}
			}
			require.NoError(t, json.Unmarshal(source.Body, &blueprint))
			require.Len(t, blueprint.Nodes, 1)
			require.Equal(t, want, blueprint.Nodes[0].Data.ResponsePolicy)
			return nil
		}))
		for _, fields := range [][]string{{"responsePolicy"}, {"responsePolicy", "content"}} {
			// With the post kind still unknown, a content selection takes the full face path.
			faces, err := store.PostFaces(ctx, []app.PostFaceRow{{ID: body, Allowed: fields}}, fields, nil)
			require.NoError(t, err)
			require.Equal(t, want, faces[body].Post.ResponsePolicy)
		}
	}
}

func TestPostCreationStateRetainsMissingParentAndSchemas(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	registry, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	store.SetRegistry(registry)
	require.NotNil(t, registry.Schemas)
	actor := createTestUser(t, ctx, pool, "post-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actor.UserID, Effective: actor.UserID})

	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		repo := tx.(*transaction).PostCreation()

		require.Same(t, registry.Schemas, repo.Schemas())
		state, err := repo.State(ctx, uuid.New(), "text")
		require.ErrorIs(t, err, domain.ErrNotFound)
		require.Nil(t, state)
		return nil
	})
	require.NoError(t, err)
}
