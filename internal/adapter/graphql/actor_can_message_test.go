package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// TestActorCanMessageOnFaces: ActorCan.message is the CREATE_MESSAGE verdict on the actor,
// answered by the actor's own face: on a user's node and on
// a space page's leads in the page's one read, equal to F1 for every viewer, false for a closed contact, never an error.
func TestActorCanMessageOnFaces(t *testing.T) {
	t.Parallel()
	f := newContactFixture(t)
	viewer, _ := inviteUser(t, f.pool, "Vera Viewer")
	open, _ := inviteUser(t, f.pool, "Otto Open")
	keeper, _ := inviteUser(t, f.pool, "Kim Keeper")
	closed := inviteOrganization(t, f.pool, keeper, "Closed org")
	f.setContact(t, keeper, closed, "nobody")
	for _, member := range []struct {
		actor uuid.UUID
		role  string
	}{{open, "lead"}, {closed, "lead"}, {viewer, "member"}} {
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3)`, member.actor, f.space, member.role)
		require.NoError(t, err)
	}
	f1 := func(actor app.ActorContext, target uuid.UUID) (allowed bool) {
		require.NoError(t, pgscope.New(f.pool).Read(app.WithActor(t.Context(), actor), time.Minute, pgx.TxOptions{},
			func(ctx context.Context, view *pgscope.View) error {
				return view.QueryRow(ctx, `SELECT COALESCE(bool_or(v.allowed),false)
 FROM public.authz_evaluate(ARRAY[ROW($1::uuid,'CREATE_MESSAGE'::public.authz_privilege)::public.authz_demand]) v`, target).Scan(&allowed)
			}))
		return allowed
	}
	const page = `query($s:UUID!){node(id:$s){... on Space{leads{id ... on User{can{message}} ... on Organization{can{message}}}}}}`
	const plain = `query($s:UUID!){node(id:$s){... on Space{leads{id}}}}`
	const self = `query($u:UUID!){node(id:$u){id ... on User{can{message}}}}`
	type face struct {
		ID  uuid.UUID
		Can *struct{ Message bool }
	}
	viewing := app.ActorContext{Requester: viewer, Effective: viewer}
	answer := f.do(t, viewer, page, map[string]any{"s": f.space})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var data struct{ Node struct{ Leads []face } }
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	seen := map[uuid.UUID]bool{}
	for _, lead := range data.Node.Leads {
		seen[lead.ID] = true
		require.NotNil(t, lead.Can, "lead %s answers can", lead.ID)
		require.Equal(t, f1(viewing, lead.ID), lead.Can.Message, "lead %s: the face's flag is F1's CREATE_MESSAGE", lead.ID)
	}
	require.True(t, seen[open] && seen[closed], "both leads are on the page")
	require.False(t, f1(viewing, closed), "a closed contact refuses")
	without := f.do(t, viewer, plain, map[string]any{"s": f.space})
	require.Empty(t, without.Errors, "%+v", without.Errors)
	require.Equal(t, without.Extensions.SQLQueries, answer.Extensions.SQLQueries, "can{message} adds no statement to the page")
	for _, who := range []uuid.UUID{viewer, open} { // another user's node and the viewer's own node
		own := f.do(t, viewer, self, map[string]any{"u": who})
		require.Empty(t, own.Errors, "%+v", own.Errors)
		var node struct{ Node face }
		require.NoError(t, json.Unmarshal(own.Data, &node))
		require.NotNil(t, node.Node.Can)
		require.Equal(t, f1(viewing, who), node.Node.Can.Message, "node %s", who)
	}
	// anonymous: a false or an absent node, never an error
	body, err := json.Marshal(map[string]any{"query": self, "variables": map[string]any{"u": open}})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Anonymous: true}), http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	var anonymous struct {
		Data   struct{ Node *face }
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &anonymous), response.Body.String())
	require.Empty(t, anonymous.Errors, response.Body.String())
	if anonymous.Data.Node != nil && anonymous.Data.Node.Can != nil {
		require.False(t, anonymous.Data.Node.Can.Message)
	}
}
