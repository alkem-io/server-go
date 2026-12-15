package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// Include the complete persisted rows so a refused refresh cannot supersede a job,
// touch a timestamp, or change the saved contributor configuration.
func refreshPersistedState(t *testing.T, f *documentFixture, agent uuid.UUID) string {
	t.Helper()
	var state string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT jsonb_build_object(
 'agent',to_jsonb(a),'persona',to_jsonb(p),
 'entities',(SELECT jsonb_agg(to_jsonb(e) ORDER BY e.id) FROM entity e WHERE e.id IN (a.id,p.id)),
 'jobs',(SELECT jsonb_agg(to_jsonb(i) ORDER BY i.id) FROM ai_invocation i WHERE i.agent_id=a.id),
 'events',(SELECT jsonb_agg(to_jsonb(o) ORDER BY o.id) FROM outbox o WHERE o.aggregate_id=a.id))::text
 FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id WHERE a.id=$1`, agent).Scan(&state))
	return state
}

func TestVCKnowledgeRefreshLinkedPublicEligibilityHTTP(t *testing.T) {
	// This fixture serves every operation through a one-connection pool. Holding
	// a manager transaction across the public read would fail or time out here.
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	require.EqualValues(t, 1, f.serving.Config().MaxConns)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, err := uuid.Parse(r.Header.Get("X-Test-Actor"))
		if err != nil {
			http.Error(w, "invalid test actor", http.StatusBadRequest)
			return
		}
		ctx := app.WithActor(r.Context(), app.ActorContext{Requester: actor, Effective: actor})
		f.served.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 5 * time.Second
	refresh := func(t *testing.T, actor, agent uuid.UUID) fileAnswer {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": refreshKnowledgeMutation, "variables": map[string]any{"id": agent}})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/graphql", bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Test-Actor", actor.String())
		response, err := client.Do(request)
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var answer fileAnswer
		require.NoError(t, json.NewDecoder(response.Body).Decode(&answer))
		return answer
	}
	var output any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, &output))
	agent := ingestionAgent(t, f, "expert", "space", &f.space)
	filter := app.PostFilter{Parent: &f.space, Order: "MANUAL"}
	fields := app.PostReadFields{ParentOnly: true, Selected: []string{}}
	manager := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	_, err := f.services.Post.Read(manager, filter, 1, nil, nil, fields)
	require.NoError(t, err, "manager really can read the restricted source")
	public := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	_, err = f.services.Post.Read(public, filter, 1, nil, nil, fields)
	require.ErrorIs(t, err, domain.ErrForbidden, "public post reader really refuses this fixture")
	before := refreshPersistedState(t, f, agent)
	require.Equal(t, []string{"NOT_FOUND"}, refresh(t, f.outsider, agent).codes())
	require.Equal(t, before, refreshPersistedState(t, f, agent))
	denied := refresh(t, f.admin, agent)
	require.Equal(t, []string{"KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED"}, denied.codes())
	require.Equal(t, "Choose a public space or write knowledge for this contributor.", denied.Errors[0].Message)
	require.Equal(t, before, refreshPersistedState(t, f, agent))

	// A public source with no published posts is eligible for queue admission.
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, &output))
	faults.fail.Store(new("ReadManualPostFeed"))
	failed := refresh(t, f.admin, agent)
	faults.fail.Store(nil)
	require.Equal(t, []string{"INTERNAL"}, failed.codes(), "a canceled dependency read is transient, not a configuration refusal")
	require.Equal(t, before, refreshPersistedState(t, f, agent))
	require.Empty(t, refresh(t, f.admin, agent).Errors)
	var completed app.VCIngestionRef
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id,agent_id FROM ai_invocation WHERE agent_id=$1 AND status='pending'`, agent).Scan(&completed.InvocationID, &completed.AgentID))
	ingestionHTTPInput(t, f.services.vcIngestions, completed)
	require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: completed, Version: 1}))
	stamp := ingestionStamp(t, f, agent)
	require.NotNil(t, stamp)

	for _, status := range []string{"pending", "running"} {
		t.Run(status, func(t *testing.T) {
			ref := ingestionRefresh(t, f, agent)[0]
			if status == "running" {
				ingestionHTTPInput(t, f.services.vcIngestions, ref)
			}
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, &output))
			state := refreshPersistedState(t, f, agent)
			rejected := refresh(t, f.admin, agent)
			require.Equal(t, []string{"KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED"}, rejected.codes())
			require.Equal(t, state, refreshPersistedState(t, f, agent), "rejection cannot supersede an already admitted job")
			require.Equal(t, stamp, ingestionStamp(t, f, agent))
			var actual string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&actual))
			require.Equal(t, status, actual)
			// The prior admission still cannot bypass the capture-time anonymous check.
			router := chi.NewRouter()
			router.Get("/internal/ai/ingestions/{invocation}", httpadapter.VCIngestionInput(f.services.vcIngestions))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/internal/ai/ingestions/"+ref.InvocationID.String()+"?agent_id="+agent.String(), nil))
			require.Equal(t, http.StatusNotFound, response.Code)
			require.Equal(t, stamp, ingestionStamp(t, f, agent))
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, &output))
		})
	}
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, &output))
	for _, tc := range []struct{ engine, source string }{
		{"expert", "owned"}, {"guidance", "space"}, {"guidance", "owned"},
	} {
		t.Run(tc.engine+" "+tc.source, func(t *testing.T) {
			var selected *uuid.UUID
			if tc.source == "space" {
				selected = &f.space
			}
			other := ingestionAgent(t, f, tc.engine, tc.source, selected)
			var saved *uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, other).Scan(&saved))
			require.Empty(t, refresh(t, f.admin, other).Errors)
			var after *uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, other).Scan(&after))
			require.Equal(t, saved, after, "refresh cannot change the saved selection")
			var ref app.VCIngestionRef
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id,agent_id FROM ai_invocation WHERE agent_id=$1 AND status='pending'`, other).Scan(&ref.InvocationID, &ref.AgentID))
			input := ingestionHTTPInput(t, f.services.vcIngestions, ref)
			if tc.engine == "guidance" {
				require.Equal(t, "website", input.Type)
				require.Nil(t, input.KnowledgeID)
			} else {
				require.Equal(t, "knowledge_base", input.Type)
				require.Equal(t, saved, input.KnowledgeID)
			}
		})
	}
}

func TestVCKnowledgeRefreshPublicCheckFollowsSourceRead(t *testing.T) {
	f := newDocumentFixture(t)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Other source',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`,
		"other-source-"+uuid.NewString(), f.outsider).Scan(&source))
	agent := ingestionAgent(t, f, "expert", "space", &source)
	manager := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	_, err := f.services.Post.Read(manager, app.PostFilter{Parent: &source, Order: "MANUAL"}, 1, nil, nil, app.PostReadFields{ParentOnly: true, Selected: []string{}})
	require.ErrorIs(t, err, domain.ErrForbidden)
	state := refreshPersistedState(t, f, agent)
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, refreshKnowledgeMutation, map[string]any{"id": agent}, new(any)))
	require.Equal(t, state, refreshPersistedState(t, f, agent))
}

// Run the change after the accepted read scope has released its connection, so
// the same one-connection pool serves the authorized write before final admission.
type refreshAudienceChange struct {
	app.PostRepository
	afterRead   func()
	publicReads int
}

func (r *refreshAudienceChange) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	err := r.PostRepository.WithReadScope(ctx, read)
	if app.ActorFrom(ctx).Anonymous {
		r.publicReads++
		if err == nil && r.afterRead != nil {
			change := r.afterRead
			r.afterRead = nil
			change()
		}
	}
	return err
}

func TestVCKnowledgeRefreshAudienceChangeAfterAcceptedRead(t *testing.T) {
	f := newDocumentFixture(t, &fileFaults{})
	require.EqualValues(t, 1, f.serving.Config().MaxConns)
	for _, status := range []string{"pending", "running"} {
		t.Run(status, func(t *testing.T) {
			var output any
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, &output))
			agent := ingestionAgent(t, f, "expert", "space", &f.space)
			ref := ingestionRefresh(t, f, agent)[0]
			if status == "running" {
				ingestionHTTPInput(t, f.services.vcIngestions, ref)
			}
			before := refreshPersistedState(t, f, agent)
			posts := f.services.SpaceCreate.Posts
			original := posts.Repository
			changed := &refreshAudienceChange{PostRepository: original}
			changed.afterRead = func() {
				require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, &output))
			}
			posts.Repository = changed
			t.Cleanup(func() { posts.Repository = original })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response := f.graphql(t, ctx, f.admin, refreshKnowledgeMutation, map[string]any{"id": agent})
			var answer fileAnswer
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
			require.Equal(t, []string{"KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED"}, answer.codes())
			require.Equal(t, "Choose a public space or write knowledge for this contributor.", answer.Errors[0].Message)
			require.Nil(t, changed.afterRead, "the authorized audience change committed after an accepted anonymous read")
			require.Equal(t, 2, changed.publicReads, "the changed audience needs a new authoritative read")
			require.Equal(t, before, refreshPersistedState(t, f, agent), "stale eligibility must neither enqueue an outbox event nor supersede active work")
			var actual string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&actual))
			require.Equal(t, status, actual)
		})
	}
}
