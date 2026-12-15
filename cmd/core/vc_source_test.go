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
	vc := ingestionAgent(t, f, "expert", "space", &f.space)
	ingestionPost(t, f, f.space, "Reference", "Space reference for an expert.", "published")
	job := ingestionRefresh(t, f, vc)[0]
	ingestionHTTPInput(t, f.services.vcIngestions, job)
	require.NoError(t, f.services.vcIngestions.Complete(ctx, app.VCIngestionCompletion{VCIngestionRef: job, Version: 1}))
	require.NotNil(t, ingestionStamp(t, f, vc))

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
		require.NotContains(t, response.Body.String(), "Space reference for an expert.")
	}
}

func TestVCGuidanceInvocationIgnoresRestrictedSpace(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, new(any)))
	const restrictedText = "Unrelated restricted reference 781."
	ingestionPost(t, f, f.space, "Restricted reference", restrictedText, "published")
	vc := ingestionAgent(t, f, "guidance", "space", &f.space)
	refs := ingestionRefresh(t, f, vc)
	require.Len(t, refs, 1)
	sites := make([]string, 0, 3)
	for _, ref := range refs {
		input := ingestionHTTPInput(t, f.services.vcIngestions, ref)
		require.Equal(t, "website", input.Type)
		require.Nil(t, input.KnowledgeID)
		require.Empty(t, input.Documents)
		sites = append(sites, input.BaseURLs...)
		require.NoError(t, f.services.vcIngestions.Complete(ctx, app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
	}
	require.Equal(t, []string{"https://alkem.io", "https://welcome.alkem.io", "https://www.alkemio.org"}, sites)
	require.NotNil(t, ingestionStamp(t, f, vc))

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
			for _, field := range []string{"bodyOfKnowledgeID", "linkedSpace", "sourceType", "knowledgeRevision"} {
				require.NotContains(t, wire, field)
			}
			for _, forbidden := range []string{f.space.String(), restrictedText, `"space"`} {
				require.NotContains(t, response.Body.String(), forbidden)
			}
		}
	}
	var selected uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT knowledge_entity_id FROM agent WHERE id=$1`, vc).Scan(&selected))
	require.Equal(t, f.space, selected)
}

func TestVCLinkedRevisionTracksCompletePublicSnapshot(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	audience := func(id uuid.UUID, value string) {
		t.Helper()
		require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$value:Audience!){setSpaceAudience(id:$id,audience:$value){id}}`, map[string]any{"id": id, "value": value}, new(any)))
	}
	audience(f.space, "PUBLIC")
	var child uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Independent child',
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',NULL,$3)`,
		f.space, "child-"+uuid.NewString(), f.admin).Scan(&child))
	audience(child, "PUBLIC")
	post := ingestionPost(t, f, child, "Child answer", "Original public answer.", "published")
	vc := ingestionAgent(t, f, "expert", "space", &f.space)
	job := ingestionRefresh(t, f, vc)[0]
	initial := ingestionHTTPInput(t, f.services.vcIngestions, job)
	require.Regexp(t, "^[0-9a-f]{64}$", initial.KnowledgeRevision)
	require.Contains(t, initial.Documents, app.VCIngestionDocument{ID: post, Title: "Child answer", Content: "Original public answer.", Type: "post", Source: "alkemio://post/" + post.String()})
	require.NoError(t, f.services.vcIngestions.Complete(ctx, app.VCIngestionCompletion{VCIngestionRef: job, Version: 1}))
	stamp := ingestionStamp(t, f, vc)
	room := convRoom(t, f.pool, f.member, f.admin, false)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, room)
	require.NoError(t, err)
	service := f.services.vcInvocations
	router := chi.NewRouter()
	router.Get("/internal/ai/invocations/{invocation}", httpadapter.VCInvocationInput(service))
	var at int64
	ask := func() app.VCInvocationRef {
		t.Helper()
		at++
		question := convImportedText(t, f.pool, room, f.member, at, "What is the child answer?")
		payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
		require.NoError(t, err)
		require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
		return app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
	}
	read := func(ref app.VCInvocationRef) string {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/internal/ai/invocations/"+ref.InvocationID.String()+"?message_id="+ref.MessageID.String(), nil))
		require.Equal(t, http.StatusOK, response.Code)
		var wire map[string]any
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &wire))
		revision, ok := wire["knowledgeRevision"].(string)
		require.True(t, ok)
		require.Regexp(t, "^[0-9a-f]{64}$", revision)
		require.NotContains(t, wire, "documents")
		require.NotContains(t, response.Body.String(), "Original public answer.")
		return revision
	}
	ref := ask()
	require.Equal(t, initial.KnowledgeRevision, read(ref))
	checkChanged := func() {
		t.Helper()
		for _, question := range []app.VCInvocationRef{ref, ask()} {
			require.NotEqual(t, initial.KnowledgeRevision, read(question), "fresh and retried questions must reject the old index revision without a refresh")
		}
		require.Equal(t, stamp, ingestionStamp(t, f, vc))
	}
	audience(child, "RESTRICTED")
	checkChanged()
	audience(child, "PUBLIC")
	require.Equal(t, initial.KnowledgeRevision, read(ref), "restoring exactly the eligible snapshot is deterministic")
	_, err = f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::authz_scalar WHERE entity_id=$1 AND fact_id='draft_filter'`, post)
	require.NoError(t, err)
	checkChanged()
	_, err = f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::authz_scalar WHERE entity_id=$1 AND fact_id='draft_filter'`, post)
	require.NoError(t, err)
	require.Equal(t, initial.KnowledgeRevision, read(ref))
	_, err = f.pool.Exec(ctx, `UPDATE profile SET description='Edited answer.',updated_at=now() WHERE entity_id=$1`, post)
	require.NoError(t, err)
	checkChanged()
	_, err = f.pool.Exec(ctx, `UPDATE profile SET description='Original public answer.',updated_at=now() WHERE entity_id=$1`, post)
	require.NoError(t, err)
	require.Equal(t, initial.KnowledgeRevision, read(ref))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){deletePost(id:$id){deletedId}}`, map[string]any{"id": post}, new(any)))
	checkChanged()
}

func TestVCLinkedQuestionRejectsPermanentCaptureLimit(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, new(any)))
	vc := ingestionAgent(t, f, "expert", "space", &f.space)
	job := ingestionRefresh(t, f, vc)[0]
	ingestionHTTPInput(t, f.services.vcIngestions, job)
	require.NoError(t, f.services.vcIngestions.Complete(ctx, app.VCIngestionCompletion{VCIngestionRef: job, Version: 1}))
	stamp := ingestionStamp(t, f, vc)
	room := convRoom(t, f.pool, f.member, f.admin, false)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, room)
	require.NoError(t, err)
	service := f.services.vcInvocations
	router := chi.NewRouter()
	router.Get("/internal/ai/invocations/{invocation}", httpadapter.VCInvocationInput(service))
	var at int64
	ask := func() app.VCInvocationRef {
		t.Helper()
		at++
		question := convImportedText(t, f.pool, room, f.member, at, "Use the published knowledge.")
		payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
		require.NoError(t, err)
		require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
		return app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
	}
	ref := ask()
	input, err := service.Input(ctx, ref)
	require.NoError(t, err)
	require.NotEmpty(t, input.KnowledgeRevision)
	installCaptureLimit(t, f, f.space, "posts")
	for _, question := range []app.VCInvocationRef{ref, ask()} {
		for range 2 {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/internal/ai/invocations/"+question.InvocationID.String()+"?message_id="+question.MessageID.String(), nil))
			require.Equal(t, http.StatusNotFound, response.Code)
			require.NotContains(t, response.Body.String(), "knowledgeRevision")
			var status string
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT status FROM ai_invocation WHERE id=$1`, question.InvocationID).Scan(&status))
			require.Equal(t, "failed", status)
			require.Equal(t, stamp, ingestionStamp(t, f, vc))
		}
	}
}

func TestVCUnlinkedQuestionsOmitRevision(t *testing.T) {
	f := newDocumentFixture(t)
	for _, source := range []string{"owned", "none"} {
		t.Run(source, func(t *testing.T) {
			vc := ingestionAgent(t, f, "expert", source, nil)
			room := convRoom(t, f.pool, f.member, f.admin, false)
			_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, room)
			require.NoError(t, err)
			service := f.services.vcInvocations
			question := convImportedText(t, f.pool, room, f.member, 1, "Answer with the available knowledge.")
			payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
			require.NoError(t, err)
			require.NoError(t, service.Handle(t.Context(), app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
			ref := app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
			router := chi.NewRouter()
			router.Get("/internal/ai/invocations/{invocation}", httpadapter.VCInvocationInput(service))
			for range 2 {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/internal/ai/invocations/"+ref.InvocationID.String()+"?message_id="+question.String(), nil))
				require.Equal(t, http.StatusOK, response.Code)
				var wire map[string]any
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &wire))
				require.NotContains(t, wire, "knowledgeRevision")
				require.NotContains(t, wire, "documents")
				if source == "owned" {
					require.Contains(t, wire, "bodyOfKnowledgeID")
				} else {
					require.NotContains(t, wire, "bodyOfKnowledgeID")
				}
			}
		})
	}
}
