package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type headerRepo struct {
	app.BootRepository
	queries *[]app.SubtreeQuery
	headers map[uuid.UUID]*app.NodeHeader
	rows    []uuid.UUID
	posts   []*app.PostDocument
	err     error
}

func (r headerRepo) ReadSubtreePage(_ context.Context, query app.SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*app.SubtreeListing, error) {
	if r.queries != nil {
		*r.queries = append(*r.queries, query)
	}
	if r.err != nil {
		return nil, r.err
	}
	batch := &app.SubtreeListing{Headers: r.headers, FiltersValid: true, CursorValid: true, Ended: true}
	if r.rows != nil {
		batch.Rows, batch.RootVisible = r.rows, true
		return batch, nil
	}
	if r.headers[query.Root] != nil {
		batch.Rows = []uuid.UUID{query.Root}
	}
	return batch, nil
}

func TestWalkAndSubtreeBindThePageContract(t *testing.T) {
	root, generic, room, agent := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	kind, name := "custom", "Stored card"
	lastMessage := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
	var queries []app.SubtreeQuery
	repo := headerRepo{queries: &queries, rows: []uuid.UUID{generic, room, agent}, headers: app.BootDocument{
		generic: {ID: generic, Type: "future_type", Kind: &kind, DisplayName: &name, Privileges: []string{"READ_META"}},
		agent: {ID: agent, Type: "virtual_contributor", Kind: new("vc"), Handle: new("stored-agent"),
			DisplayName: &name, Privileges: []string{"READ_META"}, Details: app.NodeDetails{IsActor: true}},
		room: {ID: room, Type: "room", Privileges: []string{"READ"}, Details: app.NodeDetails{
			Room:              &app.NativeRoom{ID: room, Kind: "updates", MessageCount: 8, LastMessageAt: &lastMessage},
			ReadFieldVerdicts: map[string]bool{"kind": true, "messageCount": true, "lastMessageAt": true, "can.createMessage": true},
		}},
	}}
	reader := &app.SubtreeService{Repository: &repo}
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{
		Directives: Directives(), Resolvers: &Resolver{Svc: &app.Services{Subtree: reader}},
	}))
	const selections = `{edges{node{id __typename
		... on GenericNode { kind about { displayName } }
		... on Room { roomKind:kind messageCount lastMessageAt can { createMessage } }
		... on Agent { agentKind:kind }
	}} pageInfo{endCursor hasNextPage hasPreviousPage} totalCount}`
	ask := func(rootField string, cursor *string) (json.RawMessage, []json.RawMessage) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"query":     `query($root:UUID!,$after:String){ page:` + rootField + selections + `}`,
			"variables": map[string]any{"root": root, "after": cursor},
		})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/query", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var out struct {
			Data   map[string]json.RawMessage
			Errors []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
		return out.Data["page"], out.Errors
	}
	walk, errs := ask(`walk(root:$root,types:["future_type","room","virtual_contributor"],after:$after)`, nil)
	require.Empty(t, errs)
	require.Len(t, queries, 1)
	require.True(t, queries[0].WelcomeOnly)
	require.Equal(t, int32(1<<31-1), queries[0].MaxDepth)
	require.Equal(t, []string{"future_type", "room", "virtual_contributor"}, queries[0].Types)
	require.Subset(t, queries[0].Selection.Fields, []string{"kind", "messageCount", "lastMessageAt", "displayName"})
	require.Equal(t, map[string][]string{"room": {"kind", "messageCount", "lastMessageAt"}}, queries[0].Selection.SummaryFields)
	require.Contains(t, queries[0].Selection.ActorFields, "kind")
	require.Equal(t, []string{"createMessage"}, queries[0].Selection.Can)
	var page struct {
		Edges    []struct{ Node json.RawMessage }
		PageInfo struct{ EndCursor *string }
	}
	require.NoError(t, json.Unmarshal(walk, &page))
	require.Len(t, page.Edges, 3)
	require.JSONEq(t, `{"id":"`+generic.String()+`","__typename":"GenericNode","kind":"custom","about":{"displayName":"Stored card"}}`, string(page.Edges[0].Node))
	require.JSONEq(t, `{"id":"`+room.String()+`","__typename":"Room","roomKind":"UPDATES","messageCount":8,"lastMessageAt":"2026-11-27T13:00:00Z","can":{"createMessage":true}}`, string(page.Edges[1].Node))
	require.JSONEq(t, `{"id":"`+agent.String()+`","__typename":"Agent","agentKind":"VC"}`, string(page.Edges[2].Node))
	require.NotNil(t, page.PageInfo.EndCursor)

	subtree := `subtree(root:$root,types:["future_type","room","virtual_contributor"],maxDepth:2147483647,after:$after)`
	_, errs = ask(subtree, page.PageInfo.EndCursor)
	require.NotEmpty(t, errs)
	require.Len(t, queries, 1, "a walk's cursor must refuse subtree before the repository")
	_, errs = ask(subtree, nil)
	require.Empty(t, errs)
	require.Nil(t, queries[1].KindTypes)
	require.False(t, queries[1].WelcomeOnly)
	_, errs = ask(`subtree(root:$root,maxDepth:2,kinds:["updates"],kindTypes:["room"],after:$after)`, nil)
	require.Empty(t, errs)
	require.Equal(t, []string{"room"}, *queries[2].KindTypes)

	repo.rows = nil
	empty := `{"edges":[],"pageInfo":{"endCursor":null,"hasNextPage":false,"hasPreviousPage":false},"totalCount":0}`
	const walkSpaces = `walk(root:$root,types:["space"],after:$after)`
	answer, errs := ask(walkSpaces, nil)
	require.Empty(t, errs)
	require.JSONEq(t, empty, string(answer), "missing root")
	repo.headers[root] = &app.NodeHeader{ID: root, Type: "space"}
	answer, errs = ask(walkSpaces, nil)
	require.Empty(t, errs)
	require.JSONEq(t, empty, string(answer), "undisclosed root")
}

func TestRereadAfterAWriteReportsInvisibleAndFailedReads(t *testing.T) {
	id := uuid.New()
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	document, errs := gqlparser.LoadQueryWithRules(schema, `mutation($id:UUID!){deleteLink(id:$id){id ... on User{about{displayName}}}}`, nil)
	require.Empty(t, errs)
	operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0], Variables: map[string]any{"id": id}}
	field := graphql.CollectFields(operation, operation.Operation.SelectionSet, nil)[0]
	ctx := graphql.WithOperationContext(t.Context(), operation)
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Field: field})
	for _, test := range []struct {
		name    string
		failure error
	}{{"invisible", nil}, {"failed", errors.New("read failed")}} {
		t.Run(test.name, func(t *testing.T) {
			requests := []app.SubtreeQuery{}
			repo := headerRepo{err: test.failure, queries: &requests}
			reader := &app.SubtreeService{Repository: repo}
			r := &mutationResolver{&Resolver{Svc: &app.Services{Boot: &app.BootService{Reader: reader}}}}
			_, err := r.rereadNode(ctx, id)
			if test.failure == nil {
				require.ErrorIs(t, err, domain.ErrNotFound)
			} else {
				require.ErrorIs(t, err, test.failure)
			}
			require.Len(t, requests, 1)
			require.Equal(t, app.SubtreeQuery{Root: id, IncludeRoot: true,
				Selection: app.SpaceSelection{Fields: []string{"id"}, Can: []string{}, ActorFields: []string{"id", "about", "displayName"}}}, requests[0],
				"a User fragment is no space read: it is the actor face's selection")
		})
	}
}

// A re-read answers an actor face through the same per-type check as node(id): a face field reads, a field of the
// concrete type beyond the face is a removed read path (reader-2).
func TestRereadAppliesTheActorFace(t *testing.T) {
	id := uuid.New()
	handle, name := "member", "Member"
	header := &app.NodeHeader{ID: id, Type: "user", Handle: &handle, DisplayName: &name, Privileges: []string{"READ_META"},
		Details: app.NodeDetails{IsActor: true, ReadFieldVerdicts: map[string]bool{"about": true, "displayName": true}}}
	r := &mutationResolver{&Resolver{Svc: &app.Services{Boot: &app.BootService{Reader: &app.SubtreeService{Repository: headerRepo{headers: app.BootDocument{id: header}}}}}}}
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	for _, test := range []struct{ query, site string }{
		{`mutation($id:UUID!){deleteLink(id:$id){id ... on User{about{displayName}} ... on Organization{tags}}}`, ""},
		{`mutation($id:UUID!){deleteLink(id:$id){id ... on User{skills}}}`, ""},
		{`mutation($id:UUID!){deleteLink(id:$id){id ... on User{credentialTypes}}}`, "reader-2"},
	} {
		document, errs := gqlparser.LoadQueryWithRules(schema, test.query, nil)
		require.Empty(t, errs)
		operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0], Variables: map[string]any{"id": id}}
		field := graphql.CollectFields(operation, operation.Operation.SelectionSet, nil)[0]
		ctx := graphql.WithFieldContext(graphql.WithOperationContext(t.Context(), operation), &graphql.FieldContext{Field: field})
		value, err := r.rereadNode(ctx, id)
		if test.site == "" {
			require.NoError(t, err)
			require.Equal(t, id, value.(*model.User).ID)
			continue
		}
		var removed *app.RemovedReadPathError
		require.True(t, errors.As(err, &removed), err)
		require.Equal(t, test.site, removed.Site)
	}
}

func (r headerRepo) HubHostID(context.Context, string) (*uuid.UUID, error) { return nil, r.err }

func (r headerRepo) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (r headerRepo) ReadPosts(context.Context, uuid.UUID, []app.PostReadRequest) ([]app.PostPage, error) {
	return []app.PostPage{{Rows: r.posts, Readable: true}}, r.err
}

func TestPostReadServesItsRoomIdentityAndCapabilities(t *testing.T) {
	for _, test := range []struct {
		name      string
		withRoom  bool
		readError error
	}{
		{"room metadata", true, nil},
		{"post without a readable comments room", false, nil},
		{"failed page read refuses", false, errors.New("page read failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			id, roomID, actor := uuid.New(), uuid.New(), uuid.New()
			space := typedRouteSpaceHeader()
			space.Details.ReadMetaFields = []string{"id"}
			handle, name := "callout", "Callout"
			post := &app.PostDocument{ID: id, Parent: space.ID, Space: space.ID, ContentKind: "text", Status: "draft", Privileges: []string{"READ"}}
			postHeader := &app.NodeHeader{ID: id, Type: "post", ParentID: &space.ID, Handle: &handle, DisplayName: &name, Privileges: []string{"READ"}}
			headers := app.BootDocument{id: postHeader, space.ID: space}
			if test.withRoom {
				postHeader.Details.SelectedReferences = map[string]*uuid.UUID{"room": &roomID}
				headers[roomID] = &app.NodeHeader{ID: roomID, Type: "room", ParentID: &id, Privileges: []string{"READ"}, Details: app.NodeDetails{
					Room:              &app.NativeRoom{ID: roomID, Kind: "comments", MessageCount: 3},
					ReadFieldVerdicts: map[string]bool{"kind": true, "messageCount": true, "can.createMessage": true, "can.react": false, "can.deleteAny": false},
				}}
			}
			postHeader.Details.ReadFieldVerdicts = map[string]bool{"can.comment": test.withRoom, "room": test.withRoom}
			repo := headerRepo{headers: headers, posts: []*app.PostDocument{post}, err: test.readError}
			boot := &app.BootService{Repository: repo, Reader: &app.SubtreeService{Repository: repo}}
			posts := &app.PostService{Repository: repo, Boot: boot}
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Directives: Directives(), Resolvers: &Resolver{Svc: &app.Services{Boot: boot, Post: posts}}}))
			body, err := json.Marshal(map[string]any{"query": "query($id: UUID!) { post(id:$id) { id can { comment } room { __typename id entityType kind messageCount can { createMessage react deleteAny } } } }", "variables": map[string]any{"id": id}})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(app.WithActor(request.Context(), app.ActorContext{Requester: actor, Effective: actor}))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			var result struct {
				Data struct {
					Post json.RawMessage `json:"post"`
				} `json:"data"`
				Errors []json.RawMessage `json:"errors"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			if test.readError != nil {
				require.NotEmpty(t, result.Errors)
				require.JSONEq(t, "null", string(result.Data.Post))
				return
			}
			require.Empty(t, result.Errors, response.Body.String())
			var document struct {
				ID  uuid.UUID `json:"id"`
				Can struct {
					Comment bool `json:"comment"`
				} `json:"can"`
				Room json.RawMessage `json:"room"`
			}
			require.NoError(t, json.Unmarshal(result.Data.Post, &document))
			require.Equal(t, id, document.ID)
			require.Equal(t, test.withRoom, document.Can.Comment)
			if !test.withRoom {
				require.JSONEq(t, "null", string(document.Room))
				return
			}
			var room struct {
				Type         string    `json:"__typename"`
				ID           uuid.UUID `json:"id"`
				EntityType   string    `json:"entityType"`
				Kind         string    `json:"kind"`
				MessageCount int       `json:"messageCount"`
				Can          struct {
					CreateMessage bool `json:"createMessage"`
					React         bool `json:"react"`
					DeleteAny     bool `json:"deleteAny"`
				} `json:"can"`
			}
			require.NoError(t, json.Unmarshal(document.Room, &room))
			require.Equal(t, "Room", room.Type)
			require.Equal(t, roomID, room.ID)
			require.Equal(t, "room", room.EntityType)
			require.Equal(t, "COMMENTS", room.Kind)
			require.Equal(t, 3, room.MessageCount)
			require.True(t, room.Can.CreateMessage)
			require.False(t, room.Can.React)
			require.False(t, room.Can.DeleteAny)
		})
	}
}

func TestBlueprintResultReadUsesNestedNodeSelectionOnce(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	failure := errors.New("blueprint read failed")
	for _, test := range []struct {
		name, selection string
		failure         error
	}{
		{"aliased node", "first:node{id ... on Space{about{displayName}}} second:node{id ... on Space{parent{id}}}", nil},
		{"omissions only", "omissions{path code}", nil},
		{"failed read", "node{id}", failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			header := typedRouteSpaceHeader()
			requests := []app.SubtreeQuery{}
			repo := headerRepo{headers: app.BootDocument{header.ID: header}, queries: &requests, err: test.failure}
			r := &Resolver{Svc: &app.Services{Boot: &app.BootService{Reader: &app.SubtreeService{Repository: repo}}}}
			document, errs := gqlparser.LoadQueryWithRules(schema, `mutation($id:UUID!){updatePost(id:$id){`+test.selection+`}}`, nil)
			require.Empty(t, errs)
			operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0], Variables: map[string]any{"id": header.ID}}
			field := graphql.CollectFields(operation, operation.Operation.SelectionSet, nil)[0]
			ctx := graphql.WithOperationContext(t.Context(), operation)
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Field: field})
			result, err := r.blueprintResult(ctx, &app.CopyResult{Root: header.ID})
			if test.failure != nil {
				require.ErrorIs(t, err, test.failure)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			if test.name == "omissions only" {
				require.Empty(t, requests)
				return
			}
			require.Len(t, requests, 1, "node aliases share the ordinary single point read")
			require.Equal(t, header.ID, requests[0].Root)
			require.True(t, requests[0].Selection.Parents, "both aliases feed one selection")
			require.Subset(t, requests[0].Selection.Fields, []string{"id", "about", "displayName", "parent"})
			require.Equal(t, header.ID, result.Node.(*model.Space).ID)
		})
	}
}

// The face check and the per-type image masks take an actor's concrete type from concreteActor: it is the type the actor
// mappers produce (bootActor, bootParkedActor) for every mapped entity type and parked origin and for any other actor.
func TestFaceTypeIsTheMappedType(t *testing.T) {
	for _, n := range []*app.NodeHeader{{Type: "user"}, {Type: "organization"}, {Type: "virtual_contributor"}, {Type: "account"},
		{Type: "parked_actor", Details: app.NodeDetails{ParkedFrom: "user"}}, {Type: "parked_actor", Details: app.NodeDetails{ParkedFrom: "guest"}},
		{Type: "parked_actor", Details: app.NodeDetails{ParkedFrom: "organization"}}, {Type: "parked_actor", Details: app.NodeDetails{ParkedFrom: "space"}}} {
		handle := "face"
		n.ID, n.Handle = uuid.New(), &handle
		var produced string
		switch bootActor(n, nil).(type) {
		case *model.User:
			produced = "User"
		case *model.Organization:
			produced = "Organization"
		case *model.Agent:
			produced = "Agent"
		case *model.GenericActor:
			produced = "GenericActor"
		}
		require.Equal(t, produced, concreteActor(n.Type, n.Details.ParkedFrom), n.Type+" "+n.Details.ParkedFrom)
	}
}

// The actor face collects only fields declared on the actor types it reads: a Space's own fields, its can included, are
// the space face's, so a Space selection gives the actor face nothing and a Node selection gives it the Node and actor
// arms only. Before, every field selected without a type condition was collected and cast to the read-field enum.
func TestActorFaceCollectsOnlyActorFields(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	for _, test := range []struct {
		name, query string
		want        []string
	}{
		{"a space page", `{spaces{edges{node{id lastActivityAt activityScore can{update}}}}}`, []string{}},
		{"a node read", `query($id:UUID!){node(id:$id){id ... on Space{lastActivityAt} ... on User{about{displayName}}}}`,
			[]string{"id", "about", "displayName"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, errs := gqlparser.LoadQueryWithRules(schema, test.query, nil)
			require.Empty(t, errs)
			operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0], Variables: map[string]any{"id": uuid.New()}}
			selections := graphql.CollectFields(operation, operation.Operation.SelectionSet, nil)[0].Selections
			if test.name == "a space page" { // the Space nodes under the connection's edges
				edges := graphql.CollectFields(operation, selections, nil)[0].Selections
				selections = graphql.CollectFields(operation, edges, nil)[0].Selections
			}
			fields, _ := actorFieldsAndFacets(operation, []ast.SelectionSet{selections})
			require.Equal(t, test.want, fields)
		})
	}
}
