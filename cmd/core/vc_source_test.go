package main

import (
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

func TestVCInvocationStopsUsingRestrictedSpace(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	var output any
	makePublic := `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`
	require.Empty(t, f.call(t, f.admin, makePublic, map[string]any{"id": f.space}, &output))
	vc := linkedInvocationAgent(t, f, "expert")

	room := convRoom(t, f.pool, f.member, f.admin, false)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, room)
	require.NoError(t, err)
	service := f.services.vcInvocations
	router := chi.NewRouter()
	router.Get("/internal/ai/invocations/{invocation}", httpadapter.VCInvocationInput(service))
	ask := func(at int64) app.VCInvocationRef {
		t.Helper()
		question := convImportedText(t, f.pool, room, f.member, at, "What is the reference?")
		payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
		require.NoError(t, err)
		require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
		return app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
	}
	ref := ask(1)
	input, err := service.Input(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, &f.space, input.KnowledgeID)
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, &output))
	for _, r := range []app.VCInvocationRef{ref, ask(2)} {
		input, err = service.Input(ctx, r)
		require.ErrorIs(t, err, domain.ErrNotFound)
		require.Nil(t, input.KnowledgeID)
		var status string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT status FROM ai_invocation WHERE id=$1`, r.InvocationID).Scan(&status))
		require.Equal(t, "failed", status)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/internal/ai/invocations/"+r.InvocationID.String()+"?message_id="+r.MessageID.String(), nil))
		require.Equal(t, http.StatusNotFound, response.Code, "a worker retry cannot use the restricted collection")
		require.NotContains(t, response.Body.String(), f.space.String())
	}
}

func TestVCGuidanceInvocationIgnoresRestrictedSpace(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, new(any)))
	vc := linkedInvocationAgent(t, f, "guidance")

	room := convRoom(t, f.pool, f.member, f.admin, false)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, room)
	require.NoError(t, err)
	service := f.services.vcInvocations
	router := chi.NewRouter()
	router.Get("/internal/ai/invocations/{invocation}", httpadapter.VCInvocationInput(service))
	for at := int64(1); at <= 2; at++ {
		question := convImportedText(t, f.pool, room, f.member, at, "What do the public websites say?")
		payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
		require.NoError(t, err)
		require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
		ref := app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
		for range 2 {
			input, err := service.Input(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, "guidance", input.Engine)
			require.Nil(t, input.KnowledgeID)
			require.False(t, input.LinkedSpace)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/internal/ai/invocations/"+ref.InvocationID.String()+"?message_id="+question.String(), nil))
			require.Equal(t, http.StatusOK, response.Code)
			var wire map[string]any
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &wire))
			require.Equal(t, "guidance", wire["engine"])
			for _, field := range []string{"bodyOfKnowledgeID", "linkedSpace", "sourceType"} {
				require.NotContains(t, wire, field)
			}
			for _, forbidden := range []string{f.space.String(), `"space"`} {
				require.NotContains(t, response.Body.String(), forbidden)
			}
		}
	}
	var selected uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT knowledge_entity_id FROM agent WHERE id=$1`, vc).Scan(&selected))
	require.Equal(t, f.space, selected)
}

func linkedInvocationAgent(t *testing.T, f *documentFixture, engine string) uuid.UUID {
	t.Helper()
	var vc uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_agent_graph(
  (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Linked contributor',
  $2,'{}','space',$3,p_created_by=>$1)->>'agent_id')::uuid`, f.admin, engine, f.space).Scan(&vc))
	return vc
}
