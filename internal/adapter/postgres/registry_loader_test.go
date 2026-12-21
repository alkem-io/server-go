package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/reporting"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestRegistryLoaderStartup(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	data, err := LoadRegistry(context.Background(), pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(context.Background(), t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	require.NotNil(t, data.Bindings)
	var declared int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM attribute_type CROSS JOIN LATERAL jsonb_each(options->'bindings') WHERE kind='outbox'`).Scan(&declared))
	require.Len(t, data.Bindings, declared)
	require.Equal(t, 604800*time.Second, data.OutboxPublishMaxAge["document.deleted.v1"])
	require.Equal(t, 604800*time.Second, data.OutboxPublishMaxAge["document.edited.v1"])
	require.Equal(t, 7*24*time.Hour, data.OutboxPublishMaxAge["access.changed.v1"])
	require.Equal(t, 7*24*time.Hour, data.outboxRetention["access.changed.v1"].maxAge)
	const geocoding, reportingOnly = app.AboutLocationChanged, "document.office_created.v1"
	require.True(t, data.outboxRetention[geocoding].unverified)
	require.True(t, data.outboxRetention[reportingOnly].unverified)
	data.DisableOutboxBindings(reporting.Capability)
	require.True(t, data.outboxRetention[geocoding].unverified)
	require.False(t, data.outboxRetention[reportingOnly].unverified)
	require.True(t, data.reportingKinds[reportingOnly], "reporting sources are captured before optional subscriptions are filtered")
	require.True(t, data.outboxReplay["contact.message.v1"]["notifications"])
	for _, wire := range []string{
		"identity.registered.v1", "identity.email_verified.v1", "identity.password_changed.v1",
		"space.created.v1", "membership.requested.v1", "post.poll_voted.v1", "post.poll_edited.v1",
	} {
		require.NotContains(t, data.outboxReplay, wire)
	}
	for _, neverExpires := range []string{"identity.deactivate.v1", "identity.delete.v1", "identity.reactivate.v1"} {
		_, ok := data.OutboxPublishMaxAge[neverExpires]
		require.False(t, ok, "security command %s must never expire", neverExpires)
	}
	_, err = pool.Exec(t.Context(), `UPDATE attribute_type SET options='[1]' WHERE namespace='core' AND name='mention' AND kind='notification'`)
	require.NoError(t, err)
	_, err = LoadRegistryDeclarations(t.Context(), pgscope.New(pool), kind.GeneratedMirror())
	require.ErrorContains(t, err, "registry: notification purpose core.mention")
}

func TestRegistryLoaderPublishMaxAgeValidation(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	mirror := testkit.DeclareOutbox(t, ctx, pool, "fixture", "fact", false, "fixture.maxage.v1")

	_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{publish_max_age_seconds}','3600'::jsonb) WHERE namespace='fixture' AND name='maxage.v1'`)
	require.NoError(t, err)
	loaded, err := LoadRegistryDeclarations(ctx, pgscope.New(pool), mirror)
	require.NoError(t, err)
	require.Equal(t, time.Hour, loaded.OutboxPublishMaxAge["fixture.maxage.v1"])

	for _, bad := range []string{`null`, `0`, `-5`, `"604800"`, `999999999999`} {
		_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{publish_max_age_seconds}',$1::jsonb) WHERE namespace='fixture' AND name='maxage.v1'`, bad)
		require.NoError(t, err)
		_, err = LoadRegistryDeclarations(ctx, pgscope.New(pool), mirror)
		require.ErrorContains(t, err, "publish_max_age_seconds", "raw=%s", bad)
	}

	_, err = pool.Exec(ctx, `UPDATE attribute_type
		SET options=(options-'publish_max_age_seconds') || '{"retention":{"published_max_age_seconds":-5}}'::jsonb
		WHERE namespace='fixture' AND name='maxage.v1'`)
	require.NoError(t, err)
	_, err = LoadRegistryDeclarations(ctx, pgscope.New(pool), mirror)
	require.ErrorContains(t, err, "published_max_age_seconds")

	for _, options := range []string{
		`{"retention":{"published_max_age_seconds":3600}}`,
		`{"publish_max_age_seconds":7200,"retention":{"published_max_age_seconds":3600}}`,
	} {
		_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=(options-'publish_max_age_seconds') || $1::jsonb
			WHERE namespace='fixture' AND name='maxage.v1'`, options)
		require.NoError(t, err)
		_, err = LoadRegistryDeclarations(ctx, pgscope.New(pool), mirror)
		require.ErrorContains(t, err, "published_max_age_seconds requires publish_max_age_seconds")
	}
}

func TestRegistryLoaderRefusesUnknownHandler(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO attribute_type(namespace,name,kind,options) VALUES('fixture','unknown','setting','{"handler":"unregistered-fixture"}')`)
	require.NoError(t, err)
	mirror := kind.GeneratedMirror()
	mirror.AttributeTypes = append(slices.Clone(mirror.AttributeTypes), kind.AttributeType{Namespace: "fixture", Name: "unknown", Kind: "setting", Governs: "value", Handler: "unregistered-fixture"})
	_, err = LoadRegistryDeclarations(ctx, pgscope.New(pool), mirror)
	require.ErrorContains(t, err, "unregistered-fixture")
}

func TestRegistryLoaderCoreCapabilityHandlers(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	_, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), nil)
	require.ErrorContains(t, err, "requires a handler map")
	handlers := consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()))
	baseline, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), handlers)
	require.NoError(t, err)
	mirror := testkit.DeclareOutbox(t, ctx, pool, "fixture", "command", false, "fixture.core.v1")
	for _, handler := range []string{"", "document", "fixture-consumer"} {
		_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{bindings,fixture}',jsonb_build_object('owner','core','handler',$1::text,'class','command','template_scope','construction','replay',false,'retention','1d')) WHERE namespace='fixture' AND name='core.v1'`, handler)
		require.NoError(t, err)
		_, err = LoadRegistry(ctx, pgscope.New(pool), mirror, handlers)
		require.Error(t, err, "a post handler is not a consumer handler")
		_, err = LoadRegistryDeclarations(ctx, pgscope.New(pool), mirror)
		if handler == "" {
			require.Error(t, err, "a declaration must name its handler")
		} else {
			require.NoError(t, err, "the file process has no Core handlers")
		}
	}
	handlers["fixture-consumer"] = registryConsumer{}
	loaded, err := LoadRegistry(ctx, pgscope.New(pool), mirror, handlers)
	require.NoError(t, err)
	expected := slices.Clone(baseline.Bindings)
	expected = append(expected, kind.Binding{Kind: "fixture.core.v1", Capability: "fixture", Owner: "core", Handler: "fixture-consumer", Replayable: false})
	require.ElementsMatch(t, expected, loaded.Bindings)
}

type registryConsumer struct{}

func (registryConsumer) Handle(context.Context, app.OutboxMessage) error { return nil }
