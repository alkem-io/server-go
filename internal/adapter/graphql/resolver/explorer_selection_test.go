package resolver

import (
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestExplorerSelectionPreflight(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	require.Equal(t, "500", schema.Query.Fields.ForName("spaces").Arguments.ForName("first").DefaultValue.Raw)
	require.Nil(t, schema.Types["SpaceFilter"].Fields.ForName("terms")) // Explorer terms are owned by search.
	const args = `(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:500)`
	for _, tc := range []struct {
		name, query string
		variables   map[string]any
		want        error
	}{
		{"card fragments", `query($include:Boolean!){feed:spaces` + args + `{edges{cursor node{...Card can{read} about{displayName tagline} leads @include(if:$include){id}}} pageInfo{hasNextPage hasPreviousPage startCursor endCursor}}} fragment Card on Space{id entityType handle url depth status}`, map[string]any{"include": false}, nil},
		{"metadata alias", `{spaces` + args + `{edges{node{profile:about{...Text}}}}} fragment Text on About {displayName tagline}`, nil, nil},
		{"point description remains admitted", `{node(id:"00000000-0000-0000-0000-000000000020"){... on Space{about{description}}}}`, nil, nil},
		{"mixed read roots", `{spaces` + args + `{edges{node{id}}} node(id:"00000000-0000-0000-0000-000000000001"){id}}`, nil, nil},
		// the admin and licensing lists: any set of listed statuses, the total, the host's name and three can flags
		{"admin list", `{spaces(filter:{depths:[0],status:[ACTIVE,DEMO,INACTIVE]},first:500){totalCount edges{cursor node{id handle status url about{displayName} host{about{displayName}} can{update delete archive}}}}}`, nil, nil},
		{"licensing list", `{spaces(filter:{depths:[0],status:[ACTIVE,DEMO,INACTIVE,ARCHIVED]},first:500){totalCount edges{node{id}}}}`, nil, nil},
		{"empty status set", `{spaces(filter:{depths:[0],status:[]}){edges{node{id}}}}`, nil, nil},
		{"membership mode", `{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE],membership:true}){edges{node{id}}}}`, nil, domain.ErrUnavailable},
		{"other depth", `{spaces(filter:{kind:SPACE,depths:[1],status:[ACTIVE]}){edges{node{id}}}}`, nil, domain.ErrUnavailable},
		{"bad later cursor", `{first:spaces` + args + `{edges{node{id}}} later:spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},after:"bad"){edges{node{id}}}}`, nil, domain.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, errs := gqlparser.LoadQueryWithRules(schema, tc.query, nil)
			require.Empty(t, errs)
			operation := &graphql.OperationContext{Doc: query, Operation: query.Operations[0], Variables: tc.variables}
			actor := uuid.New()
			ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
			ctx = graphql.WithOperationContext(ctx, operation)
			err := prepareExplorerSelection(ctx, operation)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestViewerSettingsExistsOnlyOnDesignedActor(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	_, errors := gqlparser.LoadQueryWithRules(schema, `{ viewer { settings } }`, nil)
	require.NotEmpty(t, errors)
	require.Contains(t, errors.Error(), `Cannot query field "settings" on type "Viewer"`)
	_, errors = gqlparser.LoadQueryWithRules(schema, `{ viewer { actor { settings notificationPrefs } } }`, nil)
	require.Empty(t, errors)
}

func TestDesignedReadRootsReachSelectionPreflight(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	const id = `"00000000-0000-0000-0000-000000000001"`
	for _, tc := range []struct {
		name, query string
		want        error
	}{
		{"node fragments", `{selected:node(id:` + id + `){id ... on Space{about{description facets { namespace name value }} parent{id}}}}`, nil},
		{"a model field the schema declares", `{node(id:` + id + `){... on Space{stages{id name}}}}`, nil}, // no hand list refuses it any more
		{"subspace list", `{spaces(filter:{parent:` + id + `,kind:SPACE},first:20){totalCount edges{cursor node{id pinned leads{id}}}}}`, nil},
		{"subtree card", `{subtree(root:` + id + `,maxDepth:1){totalCount edges{cursor node{id ... on Space{url can{read update}}}}}}`, nil},
		{"resolve", `{route:resolve(url:"/root/challenges/child"){state remainder node{id ... on Space{about{displayName}}} ancestors{id} closestReadable{id}}}`, nil},
		{"reference card", `{node(id:` + id + `){... on Space{parent{id url about{displayName} settings parent{id}}}}}`, nil},
		{"image aliases with other file leaves", `{node(id:` + id + `){... on Space{about{a:facets { namespace name value } b:facets { namespace name value }}}}}`, nil},
		{"image under two about aliases", `{node(id:` + id + `){... on Space{a:about{facets { namespace name value }} b:about{facets { namespace name value }}}}}`, nil},
		{"resolve node and space images", `{resolve(url:"/root"){node{... on Space{about{facets { namespace name value }}}} space{about{facets { namespace name value }}}}}`, nil},
		{"independent roots' images", `{a:node(id:` + id + `){... on Space{about{facets { namespace name value }}}} b:node(id:` + id + `){... on Space{about{facets { namespace name value }}}}}`, nil},
		{"space and lead images", `{node(id:` + id + `){... on Space{about{facets { namespace name value }} leads{about{facets { namespace name value }}}}}}`, nil},
		{"lead image aliases", `{node(id:` + id + `){... on Space{a:leads{about{facets { namespace name value }}} b:leads{about{facets { namespace name value }}}}}}`, nil},
		{"image aliases with one leaf set", `{node(id:` + id + `){... on Space{about{a:facets { namespace name value } b:facets { namespace name value }}}}}`, nil},
		// images are ReadMeta's ids by each row's own tiers: no selection's file leaves conflict
		{"nested fragment image aliases", `{node(id:` + id + `){... on Node{... on Space{about{x:facets { namespace name value } y:facets { namespace name value }}}}}}`, nil},
		{"actor and user fragments' images", `{viewer{actor{a:about{facets { namespace name value }} ... on User{b:about{facets { namespace name value }}}}}}`, nil},
		{"disjoint types' images", `{node(id:` + id + `){... on Organization{about{facets { namespace name value }}} ... on User{about{facets { namespace name value }}}}}`, nil}, // never the same row
		{"resolved space can", `{resolve(url:"/root/child"){space{can{read}}}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			document, errs := gqlparser.LoadQueryWithRules(schema, tc.query, nil)
			require.Empty(t, errs)
			operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0]}
			err := prepareExplorerSelection(t.Context(), operation)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestFoundationConfigSelectionPreflight(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	for _, tc := range []struct {
		name, query string
		variables   map[string]any
		want        error
	}{
		{"legal links", `{config{links{key url}}}`, nil, nil},
		{"aliases and fragments", `{legal:config{...Legal}} fragment Legal on Config{items:links{name:key href:url}}`, nil, nil},
		{"foundation config", `{config{platformId languages defaultLanguage features links{key url} authentication{kratosPublicUrl} authProviders iframeAllowlist telemetry{environment sentry{enabled endpoint submitPII environment} apm{rumEnabled endpoint}} geo{enabled endpoint} versions{server}}}`, nil, nil},
		{"skipped feature config", `query($extra:Boolean!){config{links{key url} pointers @include(if:$extra){forumSpace}}}`, map[string]any{"extra": false}, nil},
		{"assistant config", `{config{assistantCapabilities{name displayName description kind}}}`, nil, nil},
		{"mixed node root", `{config{links{key url}} node(id:"00000000-0000-0000-0000-000000000001"){id}}`, nil, nil},
		{"invalid later spaces", `{config{links{key url}} spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},after:"bad"){edges{node{id}}}}`, nil, domain.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, errs := gqlparser.LoadQueryWithRules(schema, tc.query, nil)
			require.Empty(t, errs)
			operation := &graphql.OperationContext{Doc: query, Operation: query.Operations[0], Variables: tc.variables}
			actor := uuid.New()
			ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
			ctx = graphql.WithOperationContext(ctx, operation)
			err := prepareExplorerSelection(ctx, operation)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestFoundationViewerSelectionPreflight(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	for _, tc := range []struct {
		name, query string
		variables   map[string]any
		want        error
	}{
		{"issued document", `{config{links{key url}} viewer{id actor{id actorType url about{displayName tagline} settings notificationPrefs} session{authenticated issuedAt fresh authMethods} language homeSpace{id url}}}`, nil, nil},
		{"aliases fragments directives", `query($extra:Boolean!){person:viewer{identity:actor{...Face ... on User{settings @include(if:$extra)}} session{fresh}}} fragment Face on Actor{id about{title:displayName}}`, map[string]any{"extra": false}, nil},
		{"selected settings", `query($extra:Boolean!){viewer{actor{... on User{settings @include(if:$extra)}}}}`, map[string]any{"extra": true}, nil},
		// the home space answers the dashboard's space card (client V2DashboardRecentSpaces), nothing beyond it
		{"home card", `{viewer{homeSpace{id url depth isContentPublic about{displayName tagline facets { namespace name value }}}}}`, nil, nil},
		// recentSpaces: the same card and its participation time, a page size CheckPage admits
		{"recent spaces", `{viewer{recentSpaces(first:5){lastParticipatedAt space{id url about{displayName}}}}}`, nil, nil},
		{"recent page size", `{viewer{recentSpaces(first:0){lastParticipatedAt}}}`, nil, domain.ErrInvalid},
		{"mixed node root", `{viewer{id} node(id:"00000000-0000-0000-0000-000000000001"){id}}`, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, errs := gqlparser.LoadQueryWithRules(schema, tc.query, nil)
			require.Empty(t, errs)
			operation := &graphql.OperationContext{Doc: query, Operation: query.Operations[0], Variables: tc.variables}
			err := prepareExplorerSelection(t.Context(), operation)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestUserPIIOutputsAreUnselectable(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	for _, selection := range []string{
		`... on User{identityEmail}`, // User.phone is produced under READ_USER_PII
		`... on User{can{readPII}}`,  // Organization.contactEmail is served under READ_ORGANIZATION_DETAILS
	} {
		_, errors := gqlparser.LoadQueryWithRules(schema, `{viewer{actor{`+selection+`}}}`, nil)
		require.NotEmpty(t, errors, selection)
	}
}

func TestAboutSDLHasOneSharedContract(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	require.Nil(t, schema.Types["Profile"])
	require.Nil(t, schema.Types["UpdateProfileInput"])
	for _, name := range []string{"Actor", "GenericActor", "User", "Organization", "Agent", "Space", "Post", "Template", "Document"} {
		field := schema.Types[name].Fields.ForName("about")
		require.NotNil(t, field, name)
		require.Equal(t, "About", field.Type.Name(), name)
		require.Equal(t, name != "Actor" && name != "GenericActor" && name != "Document", field.Type.NonNull, name)
		require.Nil(t, schema.Types[name].Fields.ForName("profile"), name)
	}
	for _, name := range []string{"updateActor", "updatePost"} {
		field := schema.Mutation.Fields.ForName(name)
		require.Equal(t, "UpdateAboutInput", field.Arguments.ForName("about").Type.Name(), name)
		require.Nil(t, field.Arguments.ForName("profile"), name)
	}
	for _, query := range []string{
		`{spaces{edges{node{profile{displayName}}}}}`,
		`{spaces{edges{node{about{sections{id}}}}}}`,
	} {
		_, errors := gqlparser.LoadQueryWithRules(schema, query, nil)
		require.NotEmpty(t, errors, query)
	}
}
