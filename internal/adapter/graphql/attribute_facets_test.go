package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

// An About facet is an attribute of the About's owner wherever it is edited: the row decides (applies to the owner's
// type, value_schema, declared write privilege); a row that does not apply answers VALIDATION by itself.
func TestAboutFacetsFollowTheAttributeRowsOnEveryOwner(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	store := postgres.NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	as := func(actor uuid.UUID) app.ActorContext { return app.ActorContext{Requester: actor, Effective: actor} }
	facet := func(name string, value any) []app.AttributeInput {
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		return []app.AttributeInput{{Namespace: "core", Name: name, Value: raw}}
	}
	attribute := func(owner uuid.UUID, name string) (n int) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
		 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name=$2`, owner, name).Scan(&n))
		return n
	}

	actors := &app.ActorService{Repo: store.Actors(), Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zaptest.NewLogger(t)}, Attributes: store,
		Settings: &app.SettingsService{Tx: store}}
	self := app.WithActor(ctx, as(f.member))
	require.ErrorIs(t, actors.UpdateActor(self, app.UpdateActorInput{ID: f.member, Facets: facet("purpose", map[string]any{"why": "x", "who": "y"})}), domain.ErrInvalid,
		"core.purpose applies to spaces only")
	require.ErrorIs(t, actors.UpdateActor(self, app.UpdateActorInput{ID: f.member, Facets: facet("user_settings", "yes")}), domain.ErrInvalid, "value_schema")
	require.ErrorIs(t, actors.UpdateActor(self, app.UpdateActorInput{ID: f.member, Facets: facet("service_profile", true)}), domain.ErrForbidden,
		"the row's declared write privilege, SET_SERVICE_PROFILE")
	require.Zero(t, attribute(f.member, "service_profile"))
	require.NoError(t, actors.UpdateActor(self, app.UpdateActorInput{ID: f.member, Facets: facet("user_settings", map[string]any{"language": "nl"})}))
	require.Equal(t, 1, attribute(f.member, "user_settings"))

	var post uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,NULL,'Witness post',NULL,NULL,$2),'text' RETURNING id`,
		f.space, f.admin).Scan(&post))
	posts := &app.PostService{Tx: store, Schemas: registry.Schemas}
	require.ErrorIs(t, posts.Update(app.WithActor(ctx, as(f.admin)), post, app.UpdatePostInput{Facets: facet("purpose", map[string]any{"why": "x", "who": "y"})}),
		domain.ErrInvalid, "no value attribute row applies to a post")
	require.Zero(t, attribute(post, "purpose"))
}
