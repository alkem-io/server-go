package http

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestStoredBlueprintCarriersUseCanonicalRegistry(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	coreActor, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: coreActor, Effective: coreActor})
	registry, err := postgres.LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	store.SetRegistry(registry)
	for _, example := range []struct{ name, raw string }{
		{"unqualified choice set", `{"root":"r","nodes":[{"key":"r","type":"document"}],"choiceSets":[{"type":"stage"}]}`},
		{"post data must be object", `{"root":"p","nodes":[{"key":"p","type":"post","data":[]}]}`},
		{"response defaults reject undeclared fields", `{"root":"p","nodes":[{"key":"p","type":"post","data":{"content_kind":"text","settings":{},"response_defaults":{"undeclared":true},"response_policy":{}}}]}`},
	} {
		t.Run(example.name, func(t *testing.T) {
			err := store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
				return app.ValidateBlueprintCarriers(ctx, tx, json.RawMessage(example.raw))
			})
			require.ErrorIs(t, err, domain.ErrInvalid)
			if example.name == "response defaults reject undeclared fields" {
				require.ErrorContains(t, err, "response defaults")
			}
		})
	}
	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return app.ValidateBlueprintCarriers(cancelled, tx, json.RawMessage(`{"root":"r","nodes":[{"key":"r","type":"document"}]}`))
	})
	require.ErrorIs(t, err, context.Canceled)
}
