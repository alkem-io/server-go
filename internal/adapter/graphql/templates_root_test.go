package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// templatesFixture: an owner's public top-level space with its space and post templates and a subspace default, the
// owner's listed public pack and unlisted pack with a space template each, and a private top-level space's template a
// stranger may not read. Each space template has a distinct body; the top-level space's has a tile and a starter post.
type templatesFixture struct {
	pool                              *pgxpool.Pool
	handler                           http.Handler
	trace                             *explorerNativeTrace
	owner, member, stranger           app.ActorContext
	account, root, privateRoot        uuid.UUID
	listed, unlisted                  uuid.UUID
	spaceTemplate, postTemplate       uuid.UUID
	packTemplate, unlistedTemplate    uuid.UUID
	hiddenTemplate                    uuid.UUID
	body, tile, post, stage, packBody uuid.UUID
	cards                             []string // the template's card url, then its body's
}

const templateSpaceSettings = `{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"%s","allow_platform_support_as_admin":false,"visibility":"active"}`

func newTemplatesFixture(t *testing.T, writes ...*templateApplyTrace) *templatesFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	f := &templatesFixture{pool: pool, trace: &explorerNativeTrace{}}
	write := func(statements func(tx pgx.Tx)) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		statements(tx)
		require.NoError(t, tx.Commit(ctx))
	}
	write(func(tx pgx.Tx) {
		var err error
		var owner, member, stranger, strangerAccount uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM (SELECT create_user_graph(NULL,$1,'Template','Owner','Template owner') g) x`,
			uuid.NewString()+"@example.test").Scan(&owner, &f.account))
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM (SELECT create_user_graph(NULL,$1,'Template','Stranger','Template stranger') g) x`,
			uuid.NewString()+"@example.test").Scan(&stranger, &strangerAccount))
		f.owner, f.stranger = app.ActorContext{Requester: owner, Effective: owner}, app.ActorContext{Requester: stranger, Effective: stranger}
		space := func(parent *uuid.UUID, name, policy string, account *uuid.UUID, creator uuid.UUID) (id uuid.UUID) {
			require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(COALESCE($1,platform_id()),$2,$3,format($4,$5::text)::jsonb,$6,$7)`,
				parent, "tpl-"+uuid.NewString(), name, templateSpaceSettings, policy, account, creator).Scan(&id))
			return id
		}
		f.root = space(nil, "Template owner space", "inherit", &f.account, owner)
		f.privateRoot = space(nil, "Stranger private space", "closed", &strangerAccount, stranger)
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid FROM create_user_graph(NULL,$1,'Template','Member','Template member') g`,
			uuid.NewString()+"@example.test").Scan(&member))
		f.member = app.ActorContext{Requester: member, Effective: member}
		_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$3)`, member, f.root, owner)
		require.NoError(t, err)
		pack := func(name string, listed bool) (id uuid.UUID) {
			require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',$1,$2,$3,NULL,NULL,$4)`, f.account, "pack-"+uuid.NewString(), name, owner).Scan(&id))
			_, err := tx.Exec(ctx, `INSERT INTO innovation_pack(id,listed,discovery_scope) VALUES($1,$2,'public')`, id, listed)
			require.NoError(t, err)
			return id
		}
		f.listed, f.unlisted = pack("Listed pack", true), pack("Unlisted pack", false)
		template := func(scope uuid.UUID, kind, name, description string, creator uuid.UUID) (id uuid.UUID) {
			require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,$2,$3,NULL,$4,$5)`, scope, "tpl-"+uuid.NewString(), name, description, creator).Scan(&id))
			_, err := tx.Exec(ctx, `INSERT INTO template(id,kind) VALUES($1,$2)`, id, kind)
			require.NoError(t, err)
			return id
		}
		f.spaceTemplate = template(f.root, "space", "Template header", "Template description", owner)
		_, err = tx.Exec(ctx, `UPDATE template SET settings='{"level":1}' WHERE id=$1`, f.spaceTemplate) // the subspace slot's level
		require.NoError(t, err)
		f.body = space(&f.spaceTemplate, "Distinct body", "inherit", nil, owner)
		f.tile = space(&f.body, "Tile one", "inherit", nil, owner)
		_, err = tx.Exec(ctx, `WITH stages AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT t.id,$1 FROM attribute_type t WHERE t.namespace='core' AND t.name='stage' RETURNING id)
 INSERT INTO choice(choice_set_id,value,description,sort_order) SELECT s.id,v.name,v.description,v.n FROM stages s,
 (VALUES('Explore','Look around',0),('Build','Make it',1)) v(name,description,n)`, f.body)
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(ctx, `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id WHERE cs.owner_entity_id=$1 AND c.value='Build'`, f.body).Scan(&f.stage))
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,stage_id,sort_order)
 VALUES(create_entity_with_profile('post',$1,NULL,'Starter callout',NULL,'Starter description',$2),'text',$3,7) RETURNING id`, f.body, owner, f.stage).Scan(&f.post))
		f.postTemplate = template(f.root, "post", "Post template", "A post template", owner)
		f.packTemplate = template(f.listed, "space", "Pack template", "In the listed pack", owner)
		f.packBody = space(&f.packTemplate, "Pack body", "inherit", nil, owner)
		f.unlistedTemplate = template(f.unlisted, "space", "Unlisted template", "In the unlisted pack", owner)
		space(&f.unlistedTemplate, "Unlisted body", "inherit", nil, owner)
		f.hiddenTemplate = template(f.privateRoot, "space", "Hidden template", "Under a private space", stranger)
		space(&f.hiddenTemplate, "Hidden body", "closed", nil, stranger)
		_, err = tx.Exec(ctx, `INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES($1,'subspace_default',$2)`, f.root, f.spaceTemplate)
		require.NoError(t, err)
		// a card on the template and on its body (the body's wins the banner); the pack template's body has none. Occurrence
		// writes are not built yet (AKF05): the cards are planted as imported templates store them, in this test's database only.
		for _, owner := range []uuid.UUID{f.spaceTemplate, f.body} {
			hash := sha256.Sum256([]byte("card " + uuid.NewString()))
			_, err = tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
			require.NoError(t, err)
			var file uuid.UUID
			require.NoError(t, tx.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(entity_bucket($1),$2,'image/png',4,'card.png',$3,'{"format":"png","format_version":1}') RETURNING id`, owner, hash[:], f.owner.Requester).Scan(&file))
			for _, statement := range []string{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, `UPDATE profile SET card_file_id=$2 WHERE entity_id=$1`} {
				_, err = tx.Exec(ctx, statement, owner, file)
				require.NoError(t, err)
			}
			f.cards = append(f.cards, "/api/files/"+file.String())
		}
	})
	configuration := pool.Config().Copy()
	configuration.AfterConnect = pgscope.PrepareConnection // Match the mounted core pool before measuring request SQL.
	configuration.ConnConfig.Tracer = f.trace
	if len(writes) != 0 {
		writes[0].explorerNativeTrace = f.trace
		configuration.ConnConfig.Tracer = writes[0]
	}
	serving, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(serving.Close)
	store := registeredStore(t, pgscope.New(serving))
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	svc := &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store}, SpaceWrites: &app.SpaceWriteService{Tx: store}, References: &app.ReferenceService{Tx: store}, TemplateWrites: &app.TemplateWriteService{Tx: store}, Post: &app.PostService{Tx: store}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives()}), true, false)
	return f
}

type templatesResponse struct {
	Extensions struct {
		SQLQueries  int `json:"sqlQueries"`
		SQLControls int `json:"sqlControls"`
	} `json:"extensions"`
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	} `json:"errors"`
}

func (f *templatesFixture) request(t *testing.T, actor app.ActorContext, query string, variables map[string]any) templatesResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	var result templatesResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

const pickerCard = `fragment CreateSpacePickerCard on Template { id kind url tags about { displayName description facets { namespace name value } }
 body { id ... on Space { about { facets { namespace name value } } } } }`

// a template card as the dialogs select it
type pickerTemplate struct {
	ID    uuid.UUID `json:"id"`
	Kind  string    `json:"kind"`
	URL   *string   `json:"url"`
	About struct {
		DisplayName string             `json:"displayName"`
		Facets      metaResponseFacets `json:"facets"`
	} `json:"about"`
	Body *struct {
		ID    uuid.UUID `json:"id"`
		About struct {
			Facets metaResponseFacets `json:"facets"`
		} `json:"about"`
	} `json:"body"`
	Scope *struct {
		ID    uuid.UUID                    `json:"id"`
		About struct{ DisplayName string } `json:"about"`
	} `json:"scope"`
	Provider *struct {
		ID    uuid.UUID                    `json:"id"`
		About struct{ DisplayName string } `json:"about"`
	} `json:"provider"`
}

const pickerDefaults = `query($root: UUID!) { templateDefaults(scope: $root) { slot template { id about { displayName } } } }`
const pickerSpaceTemplates = pickerCard + ` query($space: UUID!) { templates(scope: $space, kind: SPACE) { ...CreateSpacePickerCard } }`
const pickerLibrary = pickerCard + ` query($scope: UUID, $first: Int!, $after: String) { library(filter: { itemType: TEMPLATE, kinds: [SPACE], scope: $scope }, first: $first, after: $after) {
 edges { node { ... on Template { ...CreateSpacePickerCard scope { id ... on InnovationPack { about { displayName } } } provider { id about { displayName } } } } }
 pageInfo { hasNextPage endCursor } } }`
const templateContent = `query($template: UUID!, $after: String) {
 subtree(root: $template, includeRoot: true, maxDepth: 2, types: ["template","space","post"], first: 500, after: $after) { edges { node { id entityType
 ... on Template { about { displayName description } tags body { id } }
 ... on Space { about { displayName tagline description card: facets(namespace: "profile", names: ["card"]) { namespace name value } } tags isContentPublic stages { name description sortOrder } }
 ... on Post { about { displayName description } contentKind sortOrder stage { name } } } } pageInfo { hasNextPage endCursor } } }`

// within checks one root's response against the 011 root budget (max_sql 6) and decodes its data field.
func (f *templatesFixture) within(t *testing.T, document string, result templatesResponse, field string, into any) {
	t.Helper()
	require.Empty(t, result.Errors)
	require.LessOrEqual(t, result.Extensions.SQLQueries, testkit.Budget(t, document).MaxSQL, field)
	require.NoError(t, json.Unmarshal(result.Data[field], into))
}

func TestTemplateDefaultsReturnsAllSlotsAndMasksUnreadableStageTargetsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	ctx := t.Context()
	var hiddenPost uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Private post template',p_created_by=>$2),'post') RETURNING id`,
		f.privateRoot, f.stranger.Effective).Scan(&hiddenPost))
	var choiceSet uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id`, f.root).Scan(&choiceSet))
	for _, target := range []struct {
		name     string
		template uuid.UUID
	}{{"Visible template stage", f.postTemplate}, {"Private template stage", hiddenPost}} {
		_, err := f.pool.Exec(ctx, `WITH stage AS (INSERT INTO choice(choice_set_id,value) VALUES($1,$2) RETURNING id)
 INSERT INTO stage_template_default(stage_id,template_id) SELECT id,$3 FROM stage`, choiceSet, target.name, target.template)
		require.NoError(t, err)
	}
	const read = `query($root: UUID!) { templateDefaults(scope:$root) { slot stage { id name } template { id } } }`
	result := f.request(t, f.owner, read, map[string]any{"root": f.root})
	require.Empty(t, result.Errors)
	var slots []struct {
		Slot     string
		Stage    *struct{ ID, Name string }
		Template *struct{ ID uuid.UUID }
	}
	require.NoError(t, json.Unmarshal(result.Data["templateDefaults"], &slots))
	require.Len(t, slots, 3)
	require.Equal(t, "stage", slots[0].Slot)
	require.Equal(t, "stage", slots[1].Slot)
	require.NotNil(t, slots[0].Stage)
	require.NotNil(t, slots[1].Stage)
	require.Less(t, slots[0].Stage.ID, slots[1].Stage.ID)
	byStage := map[string]*struct{ ID uuid.UUID }{slots[0].Stage.Name: slots[0].Template, slots[1].Stage.Name: slots[1].Template}
	require.Equal(t, &struct{ ID uuid.UUID }{f.postTemplate}, byStage["Visible template stage"])
	require.Contains(t, byStage, "Private template stage")
	require.Nil(t, byStage["Private template stage"])
	require.Equal(t, "subspace_default", slots[2].Slot)
	require.Equal(t, &struct{ ID uuid.UUID }{f.spaceTemplate}, slots[2].Template)
}

// The create-subspace dialog preselects its root's subspace default; a default its caller may not read is template: null.
func TestTemplateDefaultsPreselectAndMaskOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var defaults []struct {
		Slot     string
		Template *pickerTemplate
	}
	f.within(t, pickerDefaults, f.request(t, f.owner, pickerDefaults, map[string]any{"root": f.root}), "templateDefaults", &defaults)
	require.Len(t, defaults, 1)
	require.Equal(t, "subspace_default", defaults[0].Slot)
	require.Equal(t, f.spaceTemplate, defaults[0].Template.ID)
	require.Equal(t, "Template header", defaults[0].Template.About.DisplayName)
	_, err := f.pool.Exec(t.Context(), `UPDATE template SET settings='{"level":1}' WHERE id=$1`, f.hiddenTemplate)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE template_default SET template_id=$2 WHERE owner_entity_id=$1`, f.root, f.hiddenTemplate)
	require.NoError(t, err)
	f.within(t, pickerDefaults, f.request(t, f.owner, pickerDefaults, map[string]any{"root": f.root}), "templateDefaults", &defaults)
	require.Len(t, defaults, 1)
	require.Nil(t, defaults[0].Template, "a default the caller may not read is no template")
	faced := f.request(t, f.owner, pickerDefaults, map[string]any{"root": f.privateRoot})
	require.Equal(t, "FORBIDDEN", faced.Errors[0].Extensions.Code, "a scope the caller sees only at its face is forbidden")
	unknown := f.request(t, f.owner, pickerDefaults, map[string]any{"root": uuid.Must(uuid.NewV7())})
	require.Equal(t, "NOT_FOUND", unknown.Errors[0].Extensions.Code, "an unknown scope")
}

// These five only read what the fixture seeded, so they share one fixture: it is the most expensive in the package.
func TestTemplateReadsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	t.Run("mounted space kind and body banner", func(t *testing.T) { templatesMountedSpaceKindAndBodyBanner(t, f) })
	t.Run("library picker sources and continuation", func(t *testing.T) { templatesLibraryPickerSourcesAndContinuation(t, f) })
	t.Run("content preview", func(t *testing.T) { templatesContentPreview(t, f) })
	t.Run("roots serve only selected scope fields", func(t *testing.T) { templatesRootsServeOnlySelectedScopeFields(t, f) })
	t.Run("can uses seeded node rules", func(t *testing.T) { templatesCanUsesSeededNodeRules(t, f) })
}

// The space templates of a mounted root: SPACE only, each card with its body's card (the banner's first choice) and the
// template's own; a body without a card leaves the banner to the template's.
func templatesMountedSpaceKindAndBodyBanner(t *testing.T, f *templatesFixture) {
	var templates []pickerTemplate
	f.within(t, pickerSpaceTemplates, f.request(t, f.owner, pickerSpaceTemplates, map[string]any{"space": f.root}), "templates", &templates)
	require.Len(t, templates, 1, "the post template is not a SPACE template")
	card := templates[0]
	require.Equal(t, f.spaceTemplate, card.ID)
	require.Equal(t, "SPACE", card.Kind)
	require.NotNil(t, card.URL)
	require.Equal(t, f.cards[0], "/api/files/"+card.About.Facets.image("card")["file_id"].(string))
	require.Equal(t, f.body, card.Body.ID)
	require.Equal(t, f.cards[1], "/api/files/"+card.Body.About.Facets.image("card")["file_id"].(string), "the body's card, the banner's first choice")
	var library []struct{ Node pickerTemplate }
	f.libraryPage(t, f.owner, f.account, 20, nil, &library)
	for _, edge := range library {
		require.NotNil(t, edge.Node.Body)
		require.Nil(t, edge.Node.Body.About.Facets.image("card"), "a pack body without a card leaves the banner to the template")
	}
	all := f.request(t, f.owner, `query($space: UUID!) { templates(scope: $space) { id kind } }`, map[string]any{"space": f.root})
	require.Empty(t, all.Errors)
	require.Contains(t, string(all.Data["templates"]), `"POST"`)
}

func (f *templatesFixture) libraryPage(t *testing.T, actor app.ActorContext, scope any, first int, after *string, edges any) (next *string) {
	t.Helper()
	var library struct {
		Edges    json.RawMessage
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
	}
	f.within(t, pickerLibrary, f.request(t, actor, pickerLibrary, map[string]any{"scope": scope, "first": first, "after": after}), "library", &library)
	require.NoError(t, json.Unmarshal(library.Edges, edges))
	if library.PageInfo.HasNextPage {
		return library.PageInfo.EndCursor
	}
	return nil
}

// The picker's two sources: the account's packs (every pack it hosts, its own picker) and the public library (listed
// public packs only, legacy library.service.ts:131-138), each followed by its continuation; the pack names the scope,
// its hosting account's owner the provider.
func templatesLibraryPickerSourcesAndContinuation(t *testing.T, f *templatesFixture) {
	read := func(actor app.ActorContext, scope any) (names map[uuid.UUID]string, providers map[uuid.UUID]*string) {
		names, providers = map[uuid.UUID]string{}, map[uuid.UUID]*string{}
		var after *string
		for page := 0; page == 0 || after != nil; page++ {
			var edges []struct{ Node pickerTemplate }
			after = f.libraryPage(t, actor, scope, 1, after, &edges)
			require.LessOrEqual(t, len(edges), 1)
			for _, edge := range edges {
				names[edge.Node.ID] = edge.Node.Scope.About.DisplayName
				if edge.Node.Provider != nil {
					providers[edge.Node.ID] = &edge.Node.Provider.About.DisplayName
				} else {
					providers[edge.Node.ID] = nil
				}
			}
		}
		return names, providers
	}
	account, providers := read(f.owner, f.account)
	require.Equal(t, map[uuid.UUID]string{f.packTemplate: "Listed pack", f.unlistedTemplate: "Unlisted pack"}, account)
	require.Equal(t, "Template owner", *providers[f.packTemplate])
	for _, actor := range []app.ActorContext{f.owner, f.stranger} {
		public, _ := read(actor, nil)
		require.Equal(t, map[uuid.UUID]string{f.packTemplate: "Listed pack"}, public, "an unlisted pack stays out of the public library")
	}
	// the visitor reads the public pack's template, its body by the template's own access (a body inherits its template's,
	// inheritance #42), and its provider's face card at READ_META (the one disclosure rule)
	var edges []struct{ Node pickerTemplate }
	f.libraryPage(t, app.ActorContext{Anonymous: true}, nil, 20, nil, &edges)
	require.Len(t, edges, 1)
	require.Equal(t, f.packTemplate, edges[0].Node.ID)
	require.Equal(t, "Template owner", edges[0].Node.Provider.About.DisplayName, "a provider's face at READ_META")
	require.Equal(t, f.packBody, edges[0].Node.Body.ID)
}

// One rooted preview returns the catalogue, the body space, its child space and its starter post.
func templatesContentPreview(t *testing.T, f *templatesFixture) {
	type content struct {
		Subtree *struct {
			Edges []struct {
				Node struct {
					ID          uuid.UUID
					EntityType  string
					About       struct{ DisplayName string }
					Body        *struct{ ID uuid.UUID }
					ContentKind string
					SortOrder   int
					Stage       *struct{ Name string }
					Stages      []struct {
						Name, Description string
						SortOrder         int
					}
				}
			}
		}
	}
	result := f.request(t, f.owner, templateContent, map[string]any{"template": f.spaceTemplate})
	require.Empty(t, result.Errors)
	require.Equal(t, 2, result.Extensions.SQLControls, "one read transaction")
	require.Equal(t, int64(1), f.trace.queries.Load(), "one tree statement")
	require.LessOrEqual(t, result.Extensions.SQLQueries, testkit.Budget(t, templateContent).MaxSQL)
	t.Logf("preview: ReadSubtreePage=1, sqlQueries=%d, sqlControls=%d", result.Extensions.SQLQueries, result.Extensions.SQLControls)
	var read content
	raw, err := json.Marshal(result.Data)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &read))
	require.NotNil(t, read.Subtree)
	require.NotEmpty(t, read.Subtree.Edges)
	template := read.Subtree.Edges[0].Node
	require.Equal(t, f.spaceTemplate, template.ID)
	require.Equal(t, "Template header", template.About.DisplayName)
	require.NotNil(t, template.Body)
	require.Equal(t, f.body, template.Body.ID)
	roles := map[string][]string{}
	for _, edge := range read.Subtree.Edges {
		node := edge.Node
		switch {
		case node.ID == template.Body.ID:
			roles["body"] = append(roles["body"], node.About.DisplayName)
			require.Len(t, node.Stages, 2)
			require.Equal(t, "Explore", node.Stages[0].Name)
			require.Equal(t, "Look around", node.Stages[0].Description)
			require.Equal(t, 1, node.Stages[1].SortOrder)
		case node.EntityType == "space":
			roles["tile"] = append(roles["tile"], node.About.DisplayName)
		case node.EntityType == "post":
			roles["post"] = append(roles["post"], node.About.DisplayName)
			require.Equal(t, "text", node.ContentKind)
			require.Equal(t, 7, node.SortOrder)
			require.Equal(t, "Build", node.Stage.Name)
		}
	}
	require.Equal(t, map[string][]string{"body": {"Distinct body"}, "tile": {"Tile one"}, "post": {"Starter callout"}}, roles,
		"the body's profile fills the form, its child spaces are tiles, its posts the starter callouts")
	hidden := f.request(t, f.owner, templateContent, map[string]any{"template": f.hiddenTemplate})
	require.Empty(t, hidden.Errors)
	require.JSONEq(t, `null`, string(hidden.Data["subtree"]))
}

// The settings picker includes the captured post and response-default documents in the rooted walk.
func TestPostTemplateContentPreviewOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var body, responseDefault uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,allowed_response_types,response_policy,response_defaults)
 SELECT create_entity_with_profile('post',$1,NULL,'Captured post',NULL,'Preview text',$2),'text',ARRAY['post'],
 '{"who":"members","accept_new":true}','{"body":"starter"}' RETURNING id`, f.postTemplate, f.owner.Effective).Scan(&body))
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Response default',NULL,NULL,$2,'excalidraw'),
 'excalidraw','response_default' RETURNING id`, body, f.owner.Effective).Scan(&responseDefault))
	const query = `query SettingsPostTemplateContent($template: UUID!, $after: String) {
  subtree(root: $template, includeRoot: true, maxDepth: 2, types: ["template", "post", "document"], first: 500, after: $after) {
    edges {
      node {
        id
        entityType
        ... on Template {
          kind
          body {
            id
            ... on Post {
              about { displayName description }
              contentKind
              links { id uri title description sortOrder }
              responseKind
              responsePolicy
              responseDefaults
              commentsEnabled
              content {
                ... on DocumentContent { document { id docType about { displayName } preview { url } } }
                ... on LinkContent { link { id uri title } }
                ... on GalleryContent { images { alt file { url } } }
                ... on PollContent { question options { id value sortOrder } }
              }
            }
          }
        }
        ... on Document { role docType }
      }
    }
    pageInfo { hasNextPage endCursor }
  }
}`
	// Include the previously published projection as a compatibility witness.
	for _, document := range []string{query, strings.Replace(query, `"template", "post", "document"`, `"template", "document"`, 1)} {
		before := f.trace.queries.Load()
		result := f.request(t, f.owner, document, map[string]any{"template": f.postTemplate})
		require.Empty(t, result.Errors)
		require.Equal(t, int64(1), f.trace.queries.Load()-before)
		require.Equal(t, 2, result.Extensions.SQLControls)
		require.LessOrEqual(t, result.Extensions.SQLQueries, testkit.Budget(t, document).MaxSQL)
		raw := string(result.Data["subtree"])
		for _, id := range []uuid.UUID{f.postTemplate, body, responseDefault} {
			require.Contains(t, raw, id.String())
		}
		require.Contains(t, raw, `"body":{"id":"`+body.String()+`"`)
		require.Contains(t, raw, `"commentsEnabled":true`)
		require.Contains(t, raw, `"role":"RESPONSE_DEFAULT"`)
	}

	// A task inherits its READ from a board. The template remains readable to
	// the member, but its direct task child has no board grant.
	_, err := f.pool.Exec(t.Context(), `UPDATE post SET content_kind='task' WHERE id=$1`, body)
	require.NoError(t, err)
	masked := f.request(t, f.member, query, map[string]any{"template": f.postTemplate})
	require.Empty(t, masked.Errors)
	raw := string(masked.Data["subtree"])
	require.Contains(t, raw, `"kind":"POST","body":null`)
	require.NotContains(t, raw, body.String())
}

func templatesRootsServeOnlySelectedScopeFields(t *testing.T, f *templatesFixture) {
	params := map[string]any{"root": f.root}
	library := f.request(t, f.owner,
		`query($root: UUID!) { library(filter: { itemType: INNOVATION_HUB, scope: $root }) { edges { node { id } } } }`, params)
	require.NotEmpty(t, library.Errors, "innovation hubs are listed only at platform scope")
	for _, refusal := range library.Errors {
		require.Equal(t, "UNAVAILABLE", refusal.Extensions.Code)
	}

	templates := f.request(t, f.owner,
		`query($root: UUID!) { templates(scope: $root) { id scope { id __typename ... on InnovationPack { entityType } } } }`, params)
	require.Empty(t, templates.Errors)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(templates.Data["templates"], &rows))
	scope := map[string]any{"id": f.root.String(), "__typename": "Space"}
	require.ElementsMatch(t, []map[string]any{
		{"id": f.spaceTemplate.String(), "scope": scope},
		{"id": f.postTemplate.String(), "scope": scope},
	}, rows)
}

func TestTemplateSettingsAndReadinessOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	query := `query($id: UUID!) { node(id: $id) { ... on Template { settings ready documents { id } } } }`
	params := map[string]any{"id": f.spaceTemplate}
	var ready struct {
		Settings  map[string]int
		Ready     bool
		Documents []struct{ ID uuid.UUID }
	}
	result := f.request(t, f.owner, query, params)
	require.Empty(t, result.Errors)
	require.NoError(t, json.Unmarshal(result.Data["node"], &ready))
	require.Equal(t, map[string]int{"level": 1}, ready.Settings)
	require.True(t, ready.Ready)
	require.Empty(t, ready.Documents)

	var document uuid.UUID
	err := f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Uninitialized source',NULL,NULL,$2,'excalidraw'),
 'excalidraw','standalone' RETURNING id`, f.body, f.owner.Effective).Scan(&document)
	require.NoError(t, err)
	result = f.request(t, f.owner, query, params)
	require.Empty(t, result.Errors)
	require.NoError(t, json.Unmarshal(result.Data["node"], &ready))
	require.False(t, ready.Ready)
	require.Len(t, ready.Documents, 1)
	require.Equal(t, document, ready.Documents[0].ID)

	params["id"] = f.postTemplate
	result = f.request(t, f.owner, query, params)
	require.Empty(t, result.Errors)
	require.NoError(t, json.Unmarshal(result.Data["node"], &ready))
	require.False(t, ready.Ready, "a post template without its authoring body is not ready")
}

func TestTemplateDocumentsSingleRootOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	addDocument := func(parent, creator uuid.UUID) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Walked document',NULL,NULL,$2,'excalidraw'),
 'excalidraw','standalone' RETURNING id`, parent, creator).Scan(&id))
		return id
	}
	visible := addDocument(f.tile, f.owner.Effective)
	var hiddenBody uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1`, f.hiddenTemplate).Scan(&hiddenBody))
	hidden := addDocument(hiddenBody, f.stranger.Effective)
	query := `query($id: UUID!) { node(id: $id) { ... on Template { documents { id } } } }`
	require.Empty(t, f.request(t, f.owner, `query($id: UUID!) { node(id:$id) { id } }`, map[string]any{"id": f.spaceTemplate}).Errors)

	for _, tc := range []struct {
		template uuid.UUID
		viewer   app.ActorContext
		want     uuid.UUID
	}{{f.spaceTemplate, f.owner, visible}, {f.hiddenTemplate, f.stranger, hidden}} {
		before := f.trace.queries.Load()
		result := f.request(t, tc.viewer, query, map[string]any{"id": tc.template})
		require.Empty(t, result.Errors)
		var node struct{ Documents []struct{ ID uuid.UUID } }
		require.NoError(t, json.Unmarshal(result.Data["node"], &node))
		require.Len(t, node.Documents, 1)
		require.Equal(t, tc.want, node.Documents[0].ID)
		require.Equal(t, int64(2), f.trace.queries.Load()-before)
		require.Equal(t, 3, result.Extensions.SQLQueries)
		require.Equal(t, 2, result.Extensions.SQLControls)
		t.Logf("single template: ReadSubtreePage=2, sqlQueries=%d", result.Extensions.SQLQueries)
	}
	before := f.trace.queries.Load()
	refused := f.request(t, f.owner, query, map[string]any{"id": f.hiddenTemplate})
	require.Empty(t, refused.Errors)
	require.JSONEq(t, `null`, string(refused.Data["node"]))
	require.Equal(t, int64(1), f.trace.queries.Load()-before)
	t.Logf("hidden template and document: ReadSubtreePage=1, sqlQueries=%d", refused.Extensions.SQLQueries)

	address := f.request(t, f.owner, `query($id: UUID!) { node(id:$id) { ... on Template { url } } }`, map[string]any{"id": f.spaceTemplate})
	require.Empty(t, address.Errors)
	var route struct{ URL string }
	require.NoError(t, json.Unmarshal(address.Data["node"], &route))
	require.NotEmpty(t, route.URL)
	before = f.trace.queries.Load()
	beforeKeyed := f.trace.keyed.Load()
	resolved := f.request(t, f.owner, `query($url: String!) {
 resolve(url:$url) { node { ... on Template { documents { id } } } }
}`, map[string]any{"url": route.URL})
	require.Empty(t, resolved.Errors)
	require.JSONEq(t, fmt.Sprintf(`{"node":{"documents":[{"id":%q}]}}`, visible), string(resolved.Data["resolve"]))
	require.Equal(t, int64(1), f.trace.queries.Load()-before)
	require.Equal(t, int64(1), f.trace.keyed.Load()-beforeKeyed)
	require.Equal(t, 3, resolved.Extensions.SQLQueries)
	require.Equal(t, 2, resolved.Extensions.SQLControls)

	for _, list := range []struct {
		query string
		root  uuid.UUID
	}{
		{`query($root: UUID!) { templates(scope: $root) { aliases: documents { id } } }`, f.root},
		{`query($root: UUID!) { templates(scope: $root) { ...Docs } }
 fragment Docs on Template { documents { id } }`, f.tile},
		{`query($root: UUID!) { walk(root: $root, types: ["template"]) { edges { node { ... on Template { documents { id } } } } } }`, f.root},
	} {
		before := f.trace.queries.Load()
		result := f.request(t, f.owner, list.query, map[string]any{"root": list.root})
		require.Len(t, result.Errors, 1)
		require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code)
		require.Equal(t, "Template.documents requires a single template", result.Errors[0].Message)
		require.Equal(t, before, f.trace.queries.Load())
		require.Zero(t, result.Extensions.SQLQueries)
		require.Zero(t, result.Extensions.SQLControls)
	}

	// The public field is unpaged, so a full internal page must continue at
	// the same template's cursor, including when containers occupy page rows.
	_, err := f.pool.Exec(t.Context(), `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Walked document '||g.n,NULL,NULL,$2,'excalidraw'),
 'excalidraw','standalone' FROM generate_series(1,$3) g(n)`, f.tile, f.owner.Effective, app.SpacesPageSize)
	require.NoError(t, err)
	before = f.trace.queries.Load()
	result := f.request(t, f.owner, query, map[string]any{"id": f.spaceTemplate})
	require.Empty(t, result.Errors)
	var node struct{ Documents []struct{ ID uuid.UUID } }
	require.NoError(t, json.Unmarshal(result.Data["node"], &node))
	require.Len(t, node.Documents, app.SpacesPageSize+1)
	seen := make(map[uuid.UUID]bool, len(node.Documents))
	for _, document := range node.Documents {
		require.False(t, seen[document.ID], "continuation repeated %v", document.ID)
		seen[document.ID] = true
	}
	require.True(t, seen[visible])
	require.False(t, seen[hidden])
	require.Equal(t, int64(3), f.trace.queries.Load()-before)
	require.Equal(t, 4, result.Extensions.SQLQueries)
	require.Equal(t, 2, result.Extensions.SQLControls)
	t.Logf("continued template: ReadSubtreePage=3, sqlQueries=%d", result.Extensions.SQLQueries)
}

func TestStageDefaultsBindClearAndRejectForeignChoicesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var stage uuid.UUID
	err := f.pool.QueryRow(t.Context(), `WITH set AS (
 INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id
)
INSERT INTO choice(choice_set_id,value) SELECT id,'Choice for default' FROM set RETURNING id`, f.root).Scan(&stage)
	require.NoError(t, err)

	// An unready template may be bound. Applying it is the operation that checks readiness.
	mutation := `mutation($scope: UUID!, $stage: UUID!, $template: UUID) {
 setTemplateDefault(scope:$scope,slot:"stage",stage:$stage,template:$template) {
  slot stage { id defaultTemplate { id } } template { id }
 }
}`
	variables := map[string]any{"scope": f.root, "stage": stage, "template": f.postTemplate}
	result := f.request(t, f.stranger, mutation, variables)
	require.NotEmpty(t, result.Errors)
	require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions.Code)

	variables["stage"] = f.stage
	result = f.request(t, f.owner, mutation, variables)
	require.NotEmpty(t, result.Errors)
	require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code)

	variables["stage"] = stage
	result = f.request(t, f.owner, mutation, variables)
	require.Empty(t, result.Errors)
	require.Contains(t, string(result.Data["setTemplateDefault"]), f.postTemplate.String())
	require.Contains(t, string(result.Data["setTemplateDefault"]), stage.String())
	read := `query($id: UUID!) { node(id:$id) { ... on Space { stages { id defaultTemplate { id } } } } }`
	result = f.request(t, f.owner, read, map[string]any{"id": f.root})
	require.Empty(t, result.Errors)
	require.JSONEq(t, fmt.Sprintf(`{"stages":[{"id":%q,"defaultTemplate":{"id":%q}}]}`, stage, f.postTemplate), string(result.Data["node"]))

	variables["template"] = nil
	result = f.request(t, f.owner, mutation, variables)
	require.Empty(t, result.Errors)
	require.NotContains(t, string(result.Data["setTemplateDefault"]), stage.String())
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM stage_template_default WHERE stage_id=$1`, stage).Scan(&count))
	require.Zero(t, count)
}

func templatesCanUsesSeededNodeRules(t *testing.T, f *templatesFixture) {
	catalogue := `query($scope: UUID!) { templates(scope:$scope, kind:SPACE) { id can { read update delete use } } }`
	list := f.request(t, f.owner, catalogue, map[string]any{"scope": f.root})
	require.Empty(t, list.Errors)
	require.JSONEq(t, fmt.Sprintf(`[{"id":%q,"can":{"read":true,"update":true,"delete":true,"use":true}}]`, f.spaceTemplate), string(list.Data["templates"]))
	read := `query($id: UUID!) { node(id:$id) { ... on Template { can { read update delete use } } } }`
	result := f.request(t, f.owner, read, map[string]any{"id": f.spaceTemplate})
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{"can":{"read":true,"update":true,"delete":true,"use":true}}`, string(result.Data["node"]))
	privileges := f.request(t, f.owner, `query($id: UUID!) { node(id:$id) { ... on Template { can { privileges } } } }`,
		map[string]any{"id": f.spaceTemplate})
	require.Empty(t, privileges.Errors)
	var verdicts struct{ Can struct{ Privileges []string } }
	require.NoError(t, json.Unmarshal(privileges.Data["node"], &verdicts))
	require.Subset(t, verdicts.Can.Privileges, []string{"READ", "UPDATE", "DELETE"})
}

func TestTemplateCanUseKeepsDestinationCreateGateOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var template uuid.UUID
	db := f.pool
	require.NoError(t, db.QueryRow(t.Context(), `SELECT create_entity_with_profile('template',$1,NULL,'Public starter template',
 NULL,NULL,$2,p_detail=>'{"kind":"post"}')`, f.listed, f.owner.Effective).Scan(&template))
	_, err := db.Exec(t.Context(), `SELECT create_entity_with_profile('post',$1,NULL,'Starter post',
 NULL,NULL,$2,p_detail=>'{"content_kind":"text","settings":{},"response_policy":{}}')`, template, f.owner.Effective)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `WITH s AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id)
 INSERT INTO choice(choice_set_id,value) SELECT id,'First' FROM s`, f.root)
	require.NoError(t, err)

	const can = `query($id:UUID!) { node(id:$id) { ... on Template { can { use } } } }`
	read := f.request(t, f.stranger, can, map[string]any{"id": template})
	require.Empty(t, read.Errors)
	require.JSONEq(t, `{"can":{"use":true}}`, string(read.Data["node"]))
	const create = `mutation($in:CreatePostInput!) { createPost(input:$in) { node { id } } }`
	input := map[string]any{"in": map[string]any{
		"parent": f.root, "template": template,
		"blueprint": map[string]any{"root": "post", "nodes": []any{map[string]any{
			"key": "post", "parent": nil, "profile": map[string]any{"display_name": "Copied starter"},
		}}},
	}}
	refused := f.request(t, f.stranger, create, input)
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code)
	allowed := f.request(t, f.owner, create, input)
	require.Empty(t, allowed.Errors)
	var copies int
	require.NoError(t, db.QueryRow(t.Context(), `SELECT count(*) FROM post WHERE origin_template_id=$1`, template).Scan(&copies))
	require.Equal(t, 1, copies)
}

func TestClassificationCopyRenameSelectRemoveOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var template, sourceChoice uuid.UUID
	err := f.pool.QueryRow(t.Context(), `WITH e AS (
 SELECT create_entity_with_profile('template',$1,NULL,'Classification template',NULL,NULL,$2) AS id
), t AS (
 INSERT INTO template(id,kind) SELECT id,'classification' FROM e RETURNING id
), cs AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,settings)
 SELECT t.id,a.id,'{"display_label":"Original","selection":"one","visible":true}'
 FROM t JOIN attribute_type a ON a.namespace='core' AND a.name='classification' RETURNING id,owner_entity_id
), c AS (
 INSERT INTO choice(choice_set_id,value) SELECT cs.id,'A value' FROM cs RETURNING id
)
SELECT cs.owner_entity_id,c.id FROM cs CROSS JOIN c`, f.root, f.owner.Effective).Scan(&template, &sourceChoice)
	require.NoError(t, err)

	add := `mutation($space: UUID!, $template: UUID!, $label: String) {
 addClassification(space:$space,template:$template,label:$label){
  node { ... on Space { classifications { id label values { id value } selected { id } } } }
 }
}`
	variables := map[string]any{"space": f.root, "template": template, "label": "Project  Areas"}
	result := f.request(t, f.stranger, add, variables)
	require.NotEmpty(t, result.Errors)
	require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions.Code)

	result = f.request(t, f.owner, add, variables)
	require.Empty(t, result.Errors)
	var data struct {
		Node struct {
			Classifications []struct {
				ID     uuid.UUID
				Label  string
				Values []struct{ ID uuid.UUID }
			}
		}
	}
	require.NoError(t, json.Unmarshal(result.Data["addClassification"], &data))
	require.Len(t, data.Node.Classifications, 1)
	entry := data.Node.Classifications[0]
	require.Equal(t, "Project  Areas", entry.Label)
	require.Len(t, entry.Values, 1)
	require.NotEqual(t, sourceChoice, entry.Values[0].ID)

	variables["label"] = "project areas"
	result = f.request(t, f.owner, add, variables)
	require.NotEmpty(t, result.Errors)
	require.Equal(t, "CONFLICT", result.Errors[0].Extensions.Code)

	edit := `mutation($id: UUID!, $value: UUID!) {
 updateClassification(id:$id,label:"Renamed areas",selected:[$value]) {
  classifications { id label selected { id } }
 }
}`
	editVars := map[string]any{"id": entry.ID, "value": sourceChoice}
	result = f.request(t, f.owner, edit, editVars)
	require.NotEmpty(t, result.Errors)
	require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code)

	editVars["value"] = entry.Values[0].ID
	result = f.request(t, f.owner, edit, editVars)
	require.Empty(t, result.Errors)
	require.Contains(t, string(result.Data["updateClassification"]), "Renamed areas")

	remove := `mutation($id: UUID!) { removeClassification(id:$id) { classifications { id } } }`
	result = f.request(t, f.owner, remove, map[string]any{"id": entry.ID})
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{"classifications":[]}`, string(result.Data["removeClassification"]))
}

// A CLASSIFICATION template's body is its one choice set with its ordered values and settings, the cardinality the
// pickers need, and nothing selected; a caller without READ gets no template.
func TestClassificationTemplateBodyOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var template, set, value uuid.UUID
	err := f.pool.QueryRow(t.Context(), `WITH e AS (
 SELECT create_entity_with_profile('template',$1,NULL,'Classification template',NULL,NULL,$2) AS id
), t AS (
 INSERT INTO template(id,kind) SELECT id,'classification' FROM e RETURNING id
), cs AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,settings)
 SELECT t.id,a.id,'{"display_label":"Areas","selection":"many","max":2,"visible":true}'
 FROM t JOIN attribute_type a ON a.namespace='core' AND a.name='classification' RETURNING id,owner_entity_id
), c AS (
 INSERT INTO choice(choice_set_id,value) SELECT cs.id,'A value' FROM cs RETURNING id
)
SELECT cs.owner_entity_id,cs.id,c.id FROM cs CROSS JOIN c`, f.privateRoot, f.stranger.Effective).Scan(&template, &set, &value)
	require.NoError(t, err)
	type body struct {
		ID         uuid.UUID
		EntityType string
		Label      string
		Settings   map[string]any
		Values     []struct {
			ID    uuid.UUID
			Value string
		}
		Selected []struct{ ID uuid.UUID }
	}
	const fields = `id body { id entityType ... on Classification { label settings values { id value } selected { id } } }`
	list := f.request(t, f.stranger, `query($space: UUID!) { templates(scope: $space, kind: CLASSIFICATION) { `+fields+` } }`, map[string]any{"space": f.privateRoot})
	require.Empty(t, list.Errors)
	var listed []struct {
		ID   uuid.UUID
		Body *body
	}
	require.NoError(t, json.Unmarshal(list.Data["templates"], &listed))
	var got *body
	for _, item := range listed {
		if item.ID == template {
			got = item.Body
		}
	}
	require.NotNil(t, got)
	require.Equal(t, set, got.ID)
	require.Equal(t, "choice_set", got.EntityType)
	require.Equal(t, "Areas", got.Label)
	require.Equal(t, "many", got.Settings["selection"])
	require.EqualValues(t, 2, got.Settings["max"])
	require.Len(t, got.Values, 1)
	require.Equal(t, value, got.Values[0].ID)
	require.Empty(t, got.Selected)

	node := f.request(t, f.stranger, `query($id: UUID!) { node(id: $id) { ... on Template { `+fields+` } } }`, map[string]any{"id": template})
	require.Empty(t, node.Errors)
	require.Contains(t, string(node.Data["node"]), set.String())

	denied := f.request(t, f.owner, `query($id: UUID!) { node(id: $id) { ... on Template { `+fields+` } } }`, map[string]any{"id": template})
	require.NotContains(t, string(denied.Data["node"]), set.String())
}

func TestClassificationReadUsesFoldedChoicesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var first, second uuid.UUID
	err := f.pool.QueryRow(t.Context(), `WITH set AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
 SELECT $1,id,'legacy-classification','{"selection":"many","visible":true}' FROM attribute_type
 WHERE namespace='core' AND name='classification' RETURNING id
), choices AS (
 INSERT INTO choice(choice_set_id,value,sort_order)
 SELECT set.id,x.name,x.position FROM set CROSS JOIN (VALUES ('First',0),('Second',1)) x(name,position)
 RETURNING id,sort_order
), selections AS (
 INSERT INTO label(entity_id,value_id,sort_order) SELECT $1,id,1-sort_order FROM choices
)
SELECT a.id,b.id FROM choices a CROSS JOIN choices b WHERE a.sort_order=0 AND b.sort_order=1`, f.root).Scan(&first, &second)
	require.NoError(t, err)

	args := map[string]any{"id": f.root}
	const bare = `query($id: UUID!) { node(id:$id) { id } }`
	require.Empty(t, f.request(t, f.owner, bare, args).Errors)
	baseline := f.request(t, f.owner, bare, args)
	require.Empty(t, baseline.Errors)
	query := `query($id: UUID!) { node(id:$id) { ... on Space {
 classifications { label values { id } selected { id } }
 about { facets(namespace:"profile",names:["banner"]) { namespace } }
} } }`
	result := f.request(t, f.owner, query, args)
	require.Empty(t, result.Errors)
	require.Equal(t, baseline.Extensions.SQLQueries, result.Extensions.SQLQueries, "reuse the page statement")
	require.JSONEq(t, fmt.Sprintf(`{"classifications":[{"label":"legacy-classification","values":[{"id":%q},{"id":%q}],"selected":[{"id":%q},{"id":%q}]}],"about":{"facets":[{"namespace":"profile"}]}}`,
		first, second, second, first), string(result.Data["node"]))
}

func TestTemplateMetadataOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	const mutation = `mutation($id: UUID!) {
 updateTemplate(input:{id:$id, about:{displayName:"Edited template"}, tags:["layout"], settings:{level:1}}) {
  node { ... on Template { about { displayName } tags settings body { id } } }
 }
}`
	params := map[string]any{"id": f.spaceTemplate}
	for name, actor := range map[string]app.ActorContext{
		"anonymous": {Anonymous: true}, "outsider": f.stranger, "member": f.member,
	} {
		t.Run(name, func(t *testing.T) {
			result := f.request(t, actor, mutation, params)
			require.NotEmpty(t, result.Errors)
			require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions.Code)
		})
	}
	result := f.request(t, f.owner, mutation, params)
	require.Empty(t, result.Errors)
	require.JSONEq(t, fmt.Sprintf(`{"node":{"about":{"displayName":"Edited template"},"tags":["layout"],"settings":{"level":1},"body":{"id":%q}}}`, f.body), string(result.Data["updateTemplate"]))
	const level = `mutation($id: UUID!, $settings: JSON) { updateTemplate(input:{id:$id, settings:$settings}) { node { id } } }`
	stored := func() (out string) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT settings::text FROM template WHERE id=$1`, f.spaceTemplate).Scan(&out))
		return out
	}
	for _, bad := range []any{-1, nil, 1.5} {
		refused := f.request(t, f.owner, level, map[string]any{"id": f.spaceTemplate, "settings": map[string]any{"level": bad, "columns": 3}})
		require.NotEmpty(t, refused.Errors, bad)
		require.Equal(t, "VALIDATION", refused.Errors[0].Extensions.Code, bad)
		require.JSONEq(t, `{"level":1}`, stored(), bad)
	}
	// The subspace default binds this template at level 1, so a persisted change keeps that level.
	require.Empty(t, f.request(t, f.owner, level, map[string]any{"id": f.spaceTemplate, "settings": map[string]any{"level": 1, "columns": 3}}).Errors)
	require.JSONEq(t, `{"level":1,"columns":3}`, stored())
}

type templateApplyTrace struct {
	*explorerNativeTrace
	mu         sync.Mutex
	statements []string
}

func (trace *templateApplyTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace.mu.Lock()
	trace.statements = append(trace.statements, pgscope.StatementName(data.SQL))
	trace.mu.Unlock()
	return trace.explorerNativeTrace.TraceQueryStart(ctx, conn, data)
}

func (trace *templateApplyTrace) drain() []string {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	statements := trace.statements
	trace.statements = nil
	return statements
}

func TestSpaceTemplateApplyModesOverHTTP(t *testing.T) {
	t.Parallel()
	const mutation = `mutation SpaceApplyFlowTemplate($space: UUID!, $template: UUID!, $mode: String!) {
  applyTemplate(target: $space, template: $template, mode: $mode) {
    node {
      id
    }
    omissions { code }
  }
}
`
	for _, mode := range []struct {
		name        string
		add, delete bool
	}{
		{"flow", false, false}, {"add", true, false}, {"replace", true, true}, {"delete", false, true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			tracer := &templateApplyTrace{}
			f := newTemplatesFixture(t, tracer)
			var match, removed, oldPost uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `WITH s AS (
 INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT a.id,$1 FROM attribute_type a WHERE a.namespace='core' AND a.name='stage' RETURNING id
), stages AS (
 INSERT INTO choice(choice_set_id,value,sort_order,description)
 SELECT s.id,v.name,v.n,'Old description' FROM s CROSS JOIN (VALUES('Explore',0),('Retire this stage',1)) v(name,n)
 RETURNING id,sort_order
) SELECT a.id,b.id FROM stages a,stages b WHERE a.sort_order=0 AND b.sort_order=1`, f.root).Scan(&match, &removed))
			require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,stage_id)
 VALUES(create_entity_with_profile('post',$1,NULL,'Original post',NULL,NULL,$2),'text',$3) RETURNING id`,
				f.root, f.owner.Effective, removed).Scan(&oldPost))
			_, err := f.pool.Exec(t.Context(), `UPDATE space SET current_stage_id=$2 WHERE id=$1`, f.root, removed)
			require.NoError(t, err)
			_, err = f.pool.Exec(t.Context(), `INSERT INTO stage_template_default(stage_id,template_id) VALUES($1,$3),($2,$3)`, match, removed, f.postTemplate)
			require.NoError(t, err)
			params := map[string]any{"space": f.root, "template": f.spaceTemplate, "mode": mode.name}
			for _, caller := range []app.ActorContext{{Anonymous: true}, f.stranger, f.member} {
				refused := f.request(t, caller, mutation, params)
				require.Len(t, refused.Errors, 1)
				require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code)
			}
			params["template"] = f.hiddenTemplate
			refused := f.request(t, f.owner, mutation, params)
			require.Len(t, refused.Errors, 1)
			require.Equal(t, "NOT_FOUND", refused.Errors[0].Extensions.Code)
			if !mode.add && !mode.delete {
				invalid := f.request(t, f.owner, mutation, map[string]any{"space": f.root, "template": f.spaceTemplate, "mode": "preview"})
				require.Len(t, invalid.Errors, 1)
				require.Equal(t, "VALIDATION", invalid.Errors[0].Extensions.Code)
				params["template"] = f.postTemplate
				unsupported := f.request(t, f.owner, mutation, params)
				require.Len(t, unsupported.Errors, 1)
				require.Equal(t, "VALIDATION", unsupported.Errors[0].Extensions.Code)
			}
			params["template"] = f.spaceTemplate
			var eventsBefore, eventsAfter int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind<>'access.changed.v1'`).Scan(&eventsBefore))
			if mode.add && mode.delete {
				_, err := f.pool.Exec(t.Context(), `INSERT INTO link(owner_entity_id,role,uri,created_by)
 SELECT $1,id,$2,$3 FROM attribute_type WHERE namespace='core.link_role' AND name='reference'`,
					f.post, "/api/files/"+uuid.NewString(), f.owner.Effective)
				require.NoError(t, err)
			}
			tracer.drain()
			result := f.request(t, f.owner, mutation, params)
			require.Empty(t, result.Errors)
			require.Contains(t, string(result.Data["applyTemplate"]), f.root.String())
			if mode.add && mode.delete {
				require.Contains(t, string(result.Data["applyTemplate"]), `"code":"REFERENCE_UNAVAILABLE"`)
				var links int
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM link l
 JOIN post p ON p.id=l.owner_entity_id JOIN entity e ON e.id=p.id WHERE e.parent_id=$1 AND l.uri=''`, f.root).Scan(&links))
				require.Zero(t, links, "a missing managed destination leaves no empty link")
			}
			statements := tracer.drain()
			retire, writeFlow, add := slices.Index(statements, "TombstoneRetiredPosts"), slices.Index(statements, "InsertWriteChoice"), slices.Index(statements, "InsertGraphBodyPost")
			require.NotEqual(t, -1, writeFlow)
			require.Equal(t, mode.delete, retire >= 0)
			require.Equal(t, mode.add, add >= 0)
			if mode.delete {
				require.Less(t, retire, writeFlow)
			}
			if mode.add {
				require.Less(t, writeFlow, add)
			}
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind<>'access.changed.v1'`).Scan(&eventsAfter))
			require.Equal(t, eventsBefore+1, eventsAfter, "the one search fact naming the space and its callouts")
			var stageNames []string
			var sortedIDs []uuid.UUID
			var updatedDescription string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(c.value ORDER BY sort_order),array_agg(c.id ORDER BY sort_order),
 max(c.description) FILTER (WHERE c.id=$2) FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id WHERE cs.owner_entity_id=$1`,
				f.root, match).Scan(&stageNames, &sortedIDs, &updatedDescription))
			require.Equal(t, []string{"Explore", "Build"}, stageNames)
			require.Equal(t, match, sortedIDs[0])
			require.Equal(t, "Look around", updatedDescription)
			var active, oldType string
			var current uuid.UUID
			var oldStage *uuid.UUID
			var added, retainedDefaults int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT s.current_stage_id,e.entity_type,p.stage_id,
 (SELECT count(*) FROM post cp JOIN entity ce ON ce.id=cp.id WHERE ce.parent_id=$1 AND cp.origin_template_id=$3 AND cp.stage_id=$4),
 (SELECT count(*) FROM stage_template_default WHERE stage_id=ANY(ARRAY[$5::uuid,$6::uuid]))
 FROM space s JOIN entity e ON e.id=$2 LEFT JOIN post p ON p.id=e.id WHERE s.id=$1`,
				f.root, oldPost, f.spaceTemplate, sortedIDs[1], match, removed).Scan(&current, &oldType, &oldStage, &added, &retainedDefaults))
			require.Equal(t, match, current)
			require.Equal(t, 1, retainedDefaults)
			if mode.delete {
				active = "tombstone"
				require.Nil(t, oldStage)
			} else {
				active = "post"
				require.NotNil(t, oldStage)
				require.Equal(t, match, *oldStage)
			}
			require.Equal(t, active, oldType)
			if mode.add {
				require.Equal(t, 1, added)
			} else {
				require.Zero(t, added)
			}
			t.Logf("order (delete/flow/add) %d/%d/%d, outbox change %d", retire, writeFlow, add, eventsAfter-eventsBefore)
		})
	}
}

func TestApplyTemplateFlowDefaultsMissingSubspacePhaseSidebarOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var child uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,NULL,'Subspace sidebar',
 '{"allow_callouts":true,"parent_rights_policy":"inherit","visibility":"active"}',NULL,$2)`, f.root, f.owner.Effective).Scan(&child))
	_, err := f.pool.Exec(t.Context(), `WITH cs AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id)
 INSERT INTO choice(choice_set_id,value) SELECT id,'Previous phase' FROM cs`, child)
	require.NoError(t, err)
	const apply = `mutation($target:UUID!,$source:UUID!){applyTemplate(target:$target,template:$source,mode:"flow"){node{id}}}`
	result := f.request(t, f.owner, apply, map[string]any{"target": child, "source": f.spaceTemplate})
	require.Empty(t, result.Errors)
	var first []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.settings->'sidebar'
 FROM space s JOIN choice_set cs ON cs.owner_entity_id=s.id JOIN choice c ON c.choice_set_id=cs.id
 WHERE s.id=$1 AND c.value='Explore'`, child).Scan(&first))
	require.Equal(t, []string{"intent", "createPost", "applicationButton", "search", "index"}, first)
}

func TestTemplateGuidelinesApplyRehomesFilesAndOmitsMissingOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	ctx := t.Context()
	var template uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Guideline template',p_created_by=>$2),'guidelines') RETURNING id`, f.root, f.owner.Effective).Scan(&template))
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT entity_bucket($1),content_hash,mime,size,name,content_metadata,$2,'attached' FROM file WHERE id=$3 RETURNING id`,
		template, f.owner.Effective, uuid.MustParse(strings.TrimPrefix(f.cards[0], "/api/files/"))).Scan(&source))
	exec(`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, template, source)
	sourceAddress := "/api/files/" + source.String()
	exec(`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,$2::jsonb,$3 FROM attribute_type WHERE namespace='core' AND name='guidelines'`, template,
		fmt.Sprintf(`{"text":"Copy %s"}`, sourceAddress), f.owner.Effective)
	exec(`INSERT INTO link(owner_entity_id,role,uri,file_id,created_by)
 SELECT x.owner,a.id,x.uri,x.file_id,$3 FROM attribute_type a CROSS JOIN
 (VALUES($1::uuid,'https://example.test/new',$4::uuid),($2::uuid,'https://example.test/old',NULL)) x(owner,uri,file_id)
 WHERE a.namespace='core.link_role' AND a.name='guidelines'`, template, f.root, f.owner.Effective, source)
	exec(`UPDATE storage_bucket b SET quota_bytes=(SELECT COALESCE(sum(size),0) FROM file WHERE bucket_id=b.entity_id)
 +(SELECT size FROM file WHERE id=$2) WHERE b.entity_id=entity_bucket($1)`, f.root, source)
	const apply = `mutation($target:UUID!,$template:UUID!) {
 applyTemplate(target:$target,template:$template,mode:"replace") { node { ... on Space { guidelines } } omissions { code } }
}`
	params := map[string]any{"target": f.root, "template": template}
	for _, actor := range []app.ActorContext{{Anonymous: true}, f.stranger, f.member} {
		refused := f.request(t, actor, apply, params)
		require.NotEmpty(t, refused.Errors)
		require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code)
	}
	result := f.request(t, f.owner, apply, params)
	require.Empty(t, result.Errors)
	var guideline struct {
		Node struct{ Guidelines struct{ Text string } }
	}
	require.NoError(t, json.Unmarshal(result.Data["applyTemplate"], &guideline))
	require.NotContains(t, guideline.Node.Guidelines.Text, sourceAddress)
	var copied uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT copied.id FROM file copied
 JOIN file source ON source.id=$2 AND source.content_hash=copied.content_hash
 WHERE copied.owner_entity_id=$1 AND copied.bucket_id=entity_bucket($1)`, f.root, source).Scan(&copied))
	require.Equal(t, "Copy /api/files/"+copied.String(), guideline.Node.Guidelines.Text)
	var carried uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT file_id FROM link WHERE owner_entity_id=$1 AND uri='https://example.test/new'`, f.root).Scan(&carried))
	require.Equal(t, copied, carried, "the guideline text and carried link spend one quota charge")

	links := func() []string {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT l.uri FROM link l JOIN attribute_type a ON a.id=l.role
 WHERE l.owner_entity_id=$1 AND a.namespace='core.link_role' AND a.name='guidelines'`, f.root)
		require.NoError(t, err)
		uris, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return uris
	}
	require.Equal(t, []string{"https://example.test/new"}, links())
	exec(`UPDATE entity_attribute SET value=$2::jsonb WHERE entity_id=$1`, template,
		fmt.Sprintf(`{"text":"Missing /api/files/%s"}`, uuid.New()))
	exec(`UPDATE link SET uri='https://example.test/uncommitted',file_id=NULL WHERE owner_entity_id=$1`, template)
	exec(`UPDATE profile SET description=$2 WHERE entity_id=$1`, f.root, "/api/files/"+copied.String())
	repaired := f.request(t, f.owner, apply, params)
	require.Empty(t, repaired.Errors)
	require.Contains(t, string(repaired.Data["applyTemplate"]), `"code":"REFERENCE_UNAVAILABLE"`)
	require.Equal(t, []string{"https://example.test/uncommitted"}, links())
	var text string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT v.value->>'text' FROM entity_attribute v JOIN attribute_type a ON a.id=v.attribute_type_id
 WHERE v.entity_id=$1 AND a.namespace='core' AND a.name='guidelines'`, f.root).Scan(&text))
	require.Equal(t, "Missing", strings.TrimSpace(text))

	exec(`UPDATE entity_attribute SET value='{"text":"New guidelines"}'::jsonb WHERE entity_id=$1`, template)
	require.Empty(t, f.request(t, f.owner, apply, params).Errors)
	require.Equal(t, []string{"https://example.test/uncommitted"}, links())
	var retained bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)`, f.root, copied).Scan(&retained))
	require.True(t, retained, "the remaining About address keeps the removed guideline link's file readable")
}

func TestTemplateDeclaredBodiesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	const create = `mutation($scope:UUID!,$kind:TemplateKind!,$init:TemplateInitInput,$facets:[AboutFacetInput!]) {
 createTemplate(scope:$scope,kind:$kind,about:{displayName:"Authored template",facets:$facets},init:$init){node{id}}
}`
	const update = `mutation($id:UUID!,$init:TemplateInitInput) {
 updateTemplate(input:{id:$id,init:$init}){node{id}}
}`
	const read = `query($id:UUID!) {node(id:$id) {
 ... on Template { kind ready about { facets { namespace name value } } }
}}`
	expectError := func(result templatesResponse, code string) {
		t.Helper()
		require.Len(t, result.Errors, 1)
		require.Equal(t, code, result.Errors[0].Extensions.Code, result.Errors[0].Message)
	}
	section := func(value any, links ...map[string]any) map[string]any {
		body := map[string]any{"value": value}
		if links != nil {
			body["links"] = links
		}
		return map[string]any{"section": body}
	}
	choices := func(values ...map[string]string) map[string]any {
		return map[string]any{"choiceSet": map[string]any{"settings": map[string]string{"selection": "one"}, "values": values}}
	}
	choice := func(key, value string) map[string]string { return map[string]string{"key": key, "value": value} }
	t.Run("subspace is outside the catalogue hierarchy", func(t *testing.T) {
		var subspace uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,NULL,'Nested space',
 $2::jsonb,NULL,$3,p_creator_roles=>true)`, f.root, fmt.Sprintf(templateSpaceSettings, "inherit"), f.owner.Effective).Scan(&subspace))
		refused := f.request(t, f.owner, create, map[string]any{"scope": subspace, "kind": "GUIDELINES", "init": section("Nested guideline")})
		expectError(refused, "VALIDATION")
		var children int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='template'`, subspace).Scan(&children))
		require.Zero(t, children)
	})
	missingFile := uuid.New()
	for _, tc := range []struct {
		kind                   string
		init, updated, invalid map[string]any
		want                   string
	}{
		{"GUIDELINES", section(map[string]string{"displayName": "Code of conduct", "description": "Guideline " + f.cards[0]}, map[string]any{"uri": f.cards[0], "file": strings.TrimPrefix(f.cards[0], "/api/files/"), "title": "Handbook"}),
			section(map[string]string{"displayName": "Updated conduct", "description": "Revised guideline"}, map[string]any{"uri": "https://example.test/guide"}), section("Fail /api/files/" + missingFile.String()), "Revised guideline"},
		{"RESPONSE_DEFAULT", section("Default reply"), section("Revised reply"), choices(choice("foreign", "Wrong body")), "Revised reply"},
		{"CLASSIFICATION", choices(choice("first", "Alpha"), choice("second", "Beta")),
			choices(choice("second", "Alpha"), choice("first", "Beta"), choice("third", "Gamma")),
			choices(choice("first", "One"), choice("first", "Two")), "Gamma"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			args := map[string]any{"scope": f.root, "kind": tc.kind, "init": tc.init}
			for _, caller := range []app.ActorContext{{Anonymous: true}, f.stranger, f.member} {
				expectError(f.request(t, caller, create, args), "FORBIDDEN")
			}
			mixed := map[string]any{"section": map[string]any{"value": "Section"}, "choiceSet": map[string]any{"values": []map[string]string{choice("key", "value")}}}
			expectError(f.request(t, f.owner, create, map[string]any{"scope": f.root, "kind": tc.kind, "init": mixed}), "VALIDATION")
			if tc.kind == "CLASSIFICATION" {
				reserved := choices(choice("first", "Alpha\x01Beta"))
				expectError(f.request(t, f.owner, create, map[string]any{"scope": f.root, "kind": tc.kind, "init": reserved}), "VALIDATION")
			}
			if tc.kind == "RESPONSE_DEFAULT" {
				blank := section(" \t\n\u00a0")
				expectError(f.request(t, f.owner, create, map[string]any{"scope": f.root, "kind": tc.kind, "init": blank}), "VALIDATION")
			}
			created := f.request(t, f.owner, create, args)
			require.Empty(t, created.Errors)
			var response struct{ Node struct{ ID uuid.UUID } }
			require.NoError(t, json.Unmarshal(created.Data["createTemplate"], &response))
			id := response.Node.ID
			require.NotEqual(t, uuid.Nil, id)
			readBody := func() string {
				r := f.request(t, f.owner, read, map[string]any{"id": id})
				require.Empty(t, r.Errors)
				require.LessOrEqual(t, r.Extensions.SQLQueries, testkit.Budget(t, read).MaxSQL)
				require.Equal(t, 2, r.Extensions.SQLControls)
				t.Logf("%s node SQL=%d bytes=%d", tc.kind, r.Extensions.SQLQueries, len(r.Data["node"]))
				require.Contains(t, string(r.Data["node"]), tc.kind)
				require.Contains(t, string(r.Data["node"]), `"ready":true`)
				return string(r.Data["node"])
			}
			before := readBody()
			var firstChoice uuid.UUID
			switch tc.kind {
			case "GUIDELINES":
				require.Contains(t, before, "Handbook")
				var uri string
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT l.uri FROM link l JOIN file f ON f.id=l.file_id
 WHERE l.owner_entity_id=$1 AND f.owner_entity_id=$1 AND f.bucket_id=entity_bucket($1)`, id).Scan(&uri))
				require.Contains(t, before, uri)
			case "RESPONSE_DEFAULT":
				require.Contains(t, before, "Default reply")
			case "CLASSIFICATION":
				require.Contains(t, before, `"key":"first"`)
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
 WHERE cs.owner_entity_id=$1 AND c.settings->>'key'='first'`, id).Scan(&firstChoice))
			}
			if tc.kind == "CLASSIFICATION" {
				reserved := choices(choice("first", "Alpha\x01Beta"))
				expectError(f.request(t, f.owner, update, map[string]any{"id": id, "init": reserved}), "VALIDATION")
			} else {
				facets := []map[string]string{{"namespace": "core", "name": strings.ToLower(tc.kind), "value": "Duplicate body"}}
				expectError(f.request(t, f.owner, create, map[string]any{"scope": f.root, "kind": tc.kind, "init": tc.init, "facets": facets}), "VALIDATION")
				const duplicate = `mutation($id:UUID!,$init:TemplateInitInput,$facets:[AboutFacetInput!]) {
 updateTemplate(input:{id:$id,init:$init,about:{facets:$facets}}){node{id}}
}`
				expectError(f.request(t, f.owner, duplicate, map[string]any{"id": id, "init": tc.updated, "facets": facets}), "VALIDATION")
			}
			params := map[string]any{"id": id, "init": tc.updated}
			for _, caller := range []app.ActorContext{{Anonymous: true}, f.stranger, f.member} {
				expectError(f.request(t, caller, update, params), "FORBIDDEN")
			}
			invalid := f.request(t, f.owner, update, map[string]any{"id": id, "init": tc.invalid})
			expectError(invalid, "VALIDATION")
			if tc.kind == "GUIDELINES" {
				require.Contains(t, invalid.Errors[0].Message, missingFile.String())
			}
			require.JSONEq(t, before, readBody(), "a refused edit keeps the entire body")
			changed := f.request(t, f.owner, update, params)
			require.Empty(t, changed.Errors)
			after := readBody()
			require.Contains(t, after, tc.want)
			if tc.kind == "CLASSIFICATION" {
				values, err := f.pool.Query(t.Context(), `SELECT c.settings->>'key' FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
 WHERE cs.owner_entity_id=$1 ORDER BY sort_order`, id)
				require.NoError(t, err)
				keys, err := pgx.CollectRows(values, pgx.RowTo[string])
				require.NoError(t, err)
				require.Equal(t, []string{"second", "first", "third"}, keys)
				var retained uuid.UUID
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
 WHERE cs.owner_entity_id=$1 AND c.settings->>'key'='first' AND c.value='Beta'`, id).Scan(&retained))
				require.Equal(t, firstChoice, retained)
			}
		})
	}
	const list = `query($scope:UUID!) { templates(scope:$scope) {
 kind about { facets(namespace:"core",names:["classification","response_default","guidelines"]) { name value } }
}}`
	listed := f.request(t, f.owner, list, map[string]any{"scope": f.root})
	require.Empty(t, listed.Errors)
	require.Equal(t, 2, listed.Extensions.SQLControls)
	require.LessOrEqual(t, listed.Extensions.SQLQueries, testkit.Budget(t, list).MaxSQL)
	t.Logf("templates SQL=%d bytes=%d", listed.Extensions.SQLQueries, len(listed.Data["templates"]))
	for _, changed := range []string{"Revised guideline", "Revised reply", "Gamma"} {
		require.Contains(t, string(listed.Data["templates"]), changed)
	}
}

// The space-scoped create-dialog picker serves each template's scope, the space, whatever the page holds: an id reached as
// several references takes its root, and so its status, from the parent chain (subtree.sql node).
func TestSpaceScopedPickerServesTheScopeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var older uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH e AS (SELECT create_entity_with_profile('template',$1,$2,'Older',NULL,NULL,$3) AS id)
	 INSERT INTO template(id,kind) SELECT id,'space' FROM e RETURNING id`, f.root, "tpl-"+uuid.NewString(), f.owner.Requester).Scan(&older))
	_, err := f.pool.Exec(t.Context(), `UPDATE entity SET created_at='2001-01-01' WHERE id=$1`, older)
	require.NoError(t, err)
	for _, first := range []int{20, 1, 2, 20, 1, 2} {
		answer := f.request(t, f.owner, pickerLibrary, map[string]any{"scope": f.root, "first": first})
		require.Empty(t, answer.Errors, "first=%d", first)
		require.Contains(t, string(answer.Data["library"]), `"scope":{"id":"`+f.root.String()+`"}`, "first=%d", first)
	}
}

// The personal pack template's provider is its owner, whose account hosts the pack. A read that also selects the body's
// parent reaches the owner as the template's ancestor (a parent reference) beside the provider (an actor reference), so
// the owner answers a node face carrying the actor face (#452). The provider still answers the owner's own effective
// notification preferences, the same as when the owner is reached as the provider alone, and a viewer who may not read
// them gets null either way.
func TestTemplateProviderKeepsItsPreferencesWhenAlsoAParentOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	read := func(actor app.ActorContext, parent bool) json.RawMessage {
		t.Helper()
		body := ""
		if parent {
			body = " body { id ... on Space { parent { id } } }"
		}
		result := f.request(t, actor, `query($id:UUID!){node(id:$id){... on Template{provider{id ... on User{notificationPrefs}}`+body+`}}}`,
			map[string]any{"id": f.packTemplate})
		require.Empty(t, result.Errors, "%+v", result.Errors)
		var node struct {
			Provider *struct {
				ID                uuid.UUID       `json:"id"`
				NotificationPrefs json.RawMessage `json:"notificationPrefs"`
			} `json:"provider"`
		}
		require.NoError(t, json.Unmarshal(result.Data["node"], &node))
		require.NotNil(t, node.Provider, "the template answers its provider")
		require.Equal(t, f.owner.Requester, node.Provider.ID)
		return node.Provider.NotificationPrefs
	}
	var alone, withParent map[string]map[string]bool
	require.NoError(t, json.Unmarshal(read(f.owner, false), &alone))
	require.NotEmpty(t, alone, "the owner reads their own effective preferences")
	require.NoError(t, json.Unmarshal(read(f.owner, true), &withParent))
	require.Equal(t, alone, withParent, "the same when the owner is also reached as a parent")
	for _, parent := range []bool{false, true} {
		require.JSONEq(t, `null`, string(read(f.stranger, parent)), "a viewer who may not read them gets null, never an empty value")
	}
}
