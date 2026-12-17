package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type ingestionQueriesKey struct{}

type ingestionCaptureTrace struct {
	postgres.SQLTracer
	feeds atomic.Int32
	keys  atomic.Int32
}

func (tr *ingestionCaptureTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: ReadManualPostFeed ") {
		tr.feeds.Add(1)
	}
	if strings.HasPrefix(data.SQL, "-- name: ReadPostCaptureKeys ") {
		tr.keys.Add(1)
	}
	if queries, ok := ctx.Value(ingestionQueriesKey{}).(*[]pgx.TraceQueryStartData); ok {
		switch pgscope.StatementName(data.SQL) {
		case "ReadPostCaptureKeys", "ReadManualPostFeed", "ReadPosts", "ReadSpaceCaptureKeys":
			data.Args = slices.Clone(data.Args)
			for i, arg := range data.Args {
				if ids, ok := arg.([]uuid.UUID); ok {
					data.Args[i] = slices.Clone(ids)
				}
			}
			*queries = append(*queries, data)
		}
	}
	return tr.SQLTracer.TraceQueryStart(ctx, conn, data)
}

func TestVCKnowledgeCaptureBatchesFrontiersAndStopsAtByteBudget(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
	posts := make([]uuid.UUID, 90)
	for i := range posts {
		posts[i] = ingestionPost(t, f, source, "Leaf", "Published knowledge.", "published")
	}
	ref := ingestionRefresh(t, f, agent)[0]
	trace.feeds.Store(0)
	input, err := f.services.vcIngestions.Input(t.Context(), ref)
	require.NoError(t, err)
	require.Len(t, input.Documents, 90)
	require.EqualValues(t, 2, trace.feeds.Load(), "one parent feed and one batched leaf frontier")

	// Two individually admissible profiles exceed the single capture's budget together.
	_, err = f.pool.Exec(t.Context(), `UPDATE profile SET description=repeat('x',3*1024*1024),updated_at=now() WHERE entity_id=ANY($1::uuid[])`, posts[:2])
	require.NoError(t, err)
	trace.feeds.Store(0)
	input, err = f.services.vcIngestions.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Empty(t, input.Documents)
	require.EqualValues(t, 1, trace.feeds.Load(), "the overflowing header page must stop traversal before the next frontier")
	require.Nil(t, ingestionStamp(t, f, agent))

	// Space text and post text share the same remaining budget across page reads.
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, new(any)))
	linked := ingestionAgent(t, f, "expert", "space", &f.space)
	large := ingestionPost(t, f, f.space, "Large published post", "Initial text.", "published")
	_, err = f.pool.Exec(t.Context(), `UPDATE profile SET description=repeat('s',65536),updated_at=now() WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE profile SET description=repeat('p',4*1024*1024-32768),updated_at=now() WHERE entity_id=$1`, large)
	require.NoError(t, err)
	linkedRef := ingestionRefresh(t, f, linked)[0]
	trace.feeds.Store(0)
	_, err = f.services.vcIngestions.Input(t.Context(), linkedRef)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.EqualValues(t, 1, trace.feeds.Load(), "space capture leaves less than a full page budget for posts")
}

type ingestionStartChange struct {
	app.VCIngestionRepository
	change func()
}

func (r ingestionStartChange) StartVCIngestion(ctx context.Context, ref app.VCIngestionRef, job app.VCIngestionJob) error {
	r.change()
	return r.VCIngestionRepository.StartVCIngestion(ctx, ref, job)
}

func TestVCKnowledgeInputClosesSourceChangedBeforeStart(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	ref := ingestionRefresh(t, f, agent)[0]
	service := f.services.vcIngestions
	service.Repository = ingestionStartChange{VCIngestionRepository: service.Repository, change: func() {
		require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$source:UUID!){updateAgent(id:$id,knowledge:$source){id}}`, map[string]any{"id": agent, "source": f.space}, new(any)))
	}}
	_, err := service.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	var status string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
	require.Equal(t, "failed", status)
	require.Nil(t, ingestionStamp(t, f, agent))
}

func TestVCKnowledgeRefreshExcludedDescriptionsDoNotExhaustBudget(t *testing.T) {
	f := newDocumentFixture(t)
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, new(any)))
	children := make([]uuid.UUID, 17)
	text := strings.Repeat("🌳", 65536)
	for i := range children {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Restricted child',
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',NULL,$3)`,
			f.space, "child-"+uuid.NewString(), f.admin).Scan(&children[i]))
		require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": children[i]}, new(any)))
		require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$text:String!){updateSpace(id:$id,about:{description:$text}){id}}`, map[string]any{"id": children[i], "text": text}, new(any)))
	}
	public := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	query := app.SubtreeQuery{Root: f.space, IncludeRoot: true, RequireRoot: true, MaxDepth: 1, Types: []string{"space"}, Selection: app.SpaceSelection{Fields: []string{"about", "description"}}}
	page, err := f.services.Subtree.Page(public, query, 100, nil)
	require.NoError(t, err)
	for _, child := range children {
		header := page.Headers[child]
		require.NotNil(t, header)
		require.True(t, header.CanReadField("description"))
		require.False(t, header.Has("READ"))
		require.Equal(t, text, *header.Details.Meta.Description, "ordinary metadata reads retain their selected descriptions")
	}
	query.ProfileByteLimit = 4 << 20
	page, err = f.services.Subtree.Page(public, query, 100, nil)
	require.NoError(t, err, "excluded descriptions cannot consume the ingestion profile budget")
	for _, child := range children {
		require.Nil(t, page.Headers[child].Details.Meta.Description, "capture reads do not load excluded profile text")
	}
	post := ingestionPost(t, f, f.space, "Public answer", "Small eligible source.", "published")
	agent := ingestionAgent(t, f, "expert", "space", &f.space)
	input, err := f.services.vcIngestions.Input(t.Context(), ingestionRefresh(t, f, agent)[0])
	require.NoError(t, err)
	// The fixture also publishes an office post and a memo post with no description.
	require.Len(t, input.Documents, 4)
	contents := make(map[uuid.UUID]string, len(input.Documents))
	for _, doc := range input.Documents {
		contents[doc.ID] = doc.Content
	}
	require.Equal(t, map[uuid.UUID]string{
		f.space: "", f.officePost: "", f.memoPost: "", post: "Small eligible source.",
	}, contents)
	for _, child := range children {
		require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": child}, new(any)))
	}
	_, err = f.services.vcIngestions.Input(t.Context(), ingestionRefresh(t, f, agent)[0])
	require.ErrorIs(t, err, domain.ErrNotFound, "the byte limit still refuses eligible profiles beyond the budget")
	require.Nil(t, ingestionStamp(t, f, agent))
}

func TestVCKnowledgeCaptureStopsCandidateWorkOnOversizedParent(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
	// The entity defaults install draft_filter=published. Do not write the
	// same fact again in the INSERT that creates the post and its profile.
	_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',$1,'capture-'||g,'Large sibling '||g,NULL,NULL,$2),'text',now(),$2
 FROM generate_series(1,5000) g`, source, f.admin)
	require.NoError(t, err)
	var published int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity e
 JOIN entity_fact f ON f.entity_id=e.id AND f.fact_id='draft_filter'
 WHERE e.parent_id=$1 AND e.entity_type='post' AND (f.value).string_value='published'`, source).Scan(&published))
	require.Equal(t, 5000, published)
	_, err = f.pool.Exec(t.Context(), `ANALYZE entity,post`)
	require.NoError(t, err)
	for range 2 {
		ref := ingestionRefresh(t, f, agent)[0]
		queries := []pgx.TraceQueryStartData{}
		ctx := context.WithValue(t.Context(), ingestionQueriesKey{}, &queries)
		input, err := f.services.vcIngestions.Input(ctx, ref)
		require.ErrorIs(t, err, domain.ErrNotFound)
		require.Empty(t, input.Documents)
		require.Nil(t, ingestionStamp(t, f, agent))
		require.NotEmpty(t, queries)
		candidates, entityWork, postWork := measureIngestionPostWork(t, f, queries)
		require.Equal(t, float64(101), candidates, "only the readable lookahead reaches the post reader")
		requireKeyProbesCapped(t, f, queries)
		t.Logf("5,000 siblings: %.0f authorized candidates; %.0f entity rows and %.0f post rows examined, as the planner chose", candidates, entityWork, postWork)
	}
}

func measureIngestionPostWork(t *testing.T, f *documentFixture, queries []pgx.TraceQueryStartData) (float64, float64, float64) {
	t.Helper()
	// Replay on the serving pool with the post_read_batch codec and
	// statement setup used by the authorized production reads.
	tx, err := f.serving.Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(t.Context())) }()
	require.NoError(t, pgscope.SetActorContext(t.Context(), tx, app.ActingIdentity{Requester: f.admin, Effective: f.admin}))
	var candidates, entityWork, postWork float64
	for _, query := range queries {
		var raw json.RawMessage
		require.NoError(t, tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE,FORMAT JSON) "+query.SQL, query.Args...).Scan(&raw))
		var plan []struct{ Plan ingestionPostPlan }
		require.NoError(t, json.Unmarshal(raw, &plan))
		c, e, p := plan[0].Plan.work()
		candidates, entityWork, postWork = candidates+c, entityWork+e, postWork+p
	}
	return candidates, entityWork, postWork
}

// requireKeyProbesCapped holds every key probe of a capture to what is true under any plan: it is asked for no more
// than the node budget and one key past it, and it returns no more than it was asked for. How many rows a probe
// reads to find those keys is the planner's choice, so that count is logged and never asserted.
func requireKeyProbesCapped(t *testing.T, f *documentFixture, queries []pgx.TraceQueryStartData) {
	t.Helper()
	probes := 0
	for _, query := range queries {
		name := pgscope.StatementName(query.SQL)
		if name != "ReadSpaceCaptureKeys" && name != "ReadPostCaptureKeys" {
			continue
		}
		probes++
		limit, ok := query.Args[len(query.Args)-1].(int64)
		require.True(t, ok, "%s takes its key cap last", name)
		require.LessOrEqual(t, limit, int64(1001), "%s asks for the 1,000-node budget and one key past it at most", name)
		rows, err := f.pool.Query(t.Context(), query.SQL, query.Args...)
		require.NoError(t, err)
		keys, err := pgx.CollectRows(rows, func(pgx.CollectableRow) (struct{}, error) { return struct{}{}, nil })
		require.NoError(t, err)
		require.LessOrEqual(t, int64(len(keys)), limit, "%s returns no more keys than it was asked for", name)
		_, examined, _ := measureIngestionPostWork(t, f, []pgx.TraceQueryStartData{query})
		t.Logf("%s: %d of at most %d keys returned; %.0f entity rows examined, as the planner chose", name, len(keys), limit, examined)
	}
	require.NotZero(t, probes, "the capture ran a key probe")
}

type ingestionPostPlan struct {
	Relation string              `json:"Relation Name"`
	Subplan  string              `json:"Subplan Name"`
	Rows     float64             `json:"Actual Rows"`
	Removed  float64             `json:"Rows Removed by Filter"`
	Loops    float64             `json:"Actual Loops"`
	Plans    []ingestionPostPlan `json:"Plans"`
}

// work returns the candidates the post reader was handed and the entity and post rows its plan examined. The first
// is the size of a set the query materializes and hands whole to authorization, so it is the same under any plan.
// The other two count rows read and rows filtered out, which depend on the plan.
func (p ingestionPostPlan) work() (candidates, entities, posts float64) {
	if p.Subplan == "CTE candidates" {
		candidates = p.Rows * p.Loops
	}
	switch p.Relation {
	case "entity":
		entities = (p.Rows + p.Removed) * p.Loops
	case "post":
		posts = (p.Rows + p.Removed) * p.Loops
	}
	for _, child := range p.Plans {
		c, e, post := child.work()
		candidates, entities, posts = candidates+c, entities+e, posts+post
	}
	return candidates, entities, posts
}

func TestVCKnowledgeCaptureRefillsHiddenCandidates(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, new(any)))
	// The fixture already contains two published posts.
	for range 98 {
		ingestionPost(t, f, f.space, "Published answer", "Eligible knowledge.", "published")
	}
	for range 120 {
		ingestionPost(t, f, f.space, "Hidden draft", "Must not enter the capture.", "draft")
	}
	agent := ingestionAgent(t, f, "expert", "space", &f.space)
	ref := ingestionRefresh(t, f, agent)[0]
	input, err := f.services.vcIngestions.Input(t.Context(), ref)
	require.NoError(t, err)
	require.Len(t, input.Documents, 101, "one space and all 100 readable posts after refilling hidden candidates")
	require.LessOrEqual(t, trace.keys.Load(), int32(4), "hidden rows after an almost full readable page must stay batched")
	for _, doc := range input.Documents {
		require.NotEqual(t, "Hidden draft", doc.Title)
	}
	ingestionPost(t, f, f.space, "Lookahead answer", "The source now exceeds the readable post limit.", "published")
	trace.keys.Store(0)
	input, err = f.services.vcIngestions.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound, "the 101st readable row must refuse the complete capture")
	require.LessOrEqual(t, trace.keys.Load(), int32(3), "readable lookahead must refill past hidden drafts in batches")
	require.Empty(t, input.Documents)
	require.Nil(t, ingestionStamp(t, f, agent))
}

func TestVCPermanentCaptureLimitsCloseInternalInput(t *testing.T) {
	for _, limit := range []string{"posts", "nodes", "profile", "documents"} {
		for _, status := range []string{"pending", "running"} {
			t.Run(limit+"/"+status, func(t *testing.T) {
				faults := &fileFaults{}
				f := newDocumentFixture(t, faults)
				agent := ingestionAgent(t, f, "expert", "owned", nil)
				var source uuid.UUID
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
				service := f.services.vcIngestions
				previous := ingestionRefresh(t, f, agent)[0]
				ingestionHTTPInput(t, service, previous)
				require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: previous, Version: 1}))
				stamp := ingestionStamp(t, f, agent)
				require.NotNil(t, stamp)
				ref := ingestionRefresh(t, f, agent)[0]
				if status == "running" {
					ingestionHTTPInput(t, service, ref)
				}
				installCaptureLimit(t, f, source, limit)
				router := chi.NewRouter()
				router.Get("/internal/ai/ingestions/{invocation}", httpadapter.VCIngestionInput(service))
				fetch := func(want int) {
					t.Helper()
					response := httptest.NewRecorder()
					router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/internal/ai/ingestions/"+ref.InvocationID.String()+"?agent_id="+agent.String(), nil))
					require.Equal(t, want, response.Code)
					require.NotContains(t, response.Body.String(), "documents")
					require.Equal(t, stamp, ingestionStamp(t, f, agent))
				}
				faults.fail.Store(new("ReadPostCaptureKeys"))
				fetch(http.StatusServiceUnavailable)
				faults.fail.Store(new("FinishVCIngestion"))
				fetch(http.StatusServiceUnavailable)
				var actual string
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&actual))
				require.Equal(t, status, actual, "failed close leaves the delivery retriable")
				faults.fail.Store(nil)
				fetch(http.StatusNotFound)
				fetch(http.StatusNotFound)
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&actual))
				require.Equal(t, "failed", actual)
				require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
				require.Equal(t, stamp, ingestionStamp(t, f, agent), "late success cannot complete a permanently refused capture")
			})
		}
	}
}

func installCaptureLimit(t *testing.T, f *documentFixture, source uuid.UUID, limit string) {
	t.Helper()
	switch limit {
	case "posts":
		for range 101 {
			ingestionPost(t, f, source, "Published answer", "Content.", "published")
		}
	case "nodes":
		// Publish 1,010 nodes with at most 100 direct responses on any
		// parent. Each parent explicitly accepts those text responses.
		for range 10 {
			var parent uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,response_kind,published_at,published_by)
 VALUES(create_entity_with_profile('post',$1,NULL,'Parent answer',NULL,'Content.',$2),'text','text',now(),$2) RETURNING id`, source, f.admin).Scan(&parent))
			_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',$1,NULL,'Leaf '||g,NULL,'Content.',$2),'text',now(),$2
 FROM generate_series(1,100) g`, parent, f.admin)
			require.NoError(t, err)
		}
	case "profile":
		post := ingestionPost(t, f, source, "Oversized profile", "Initial.", "published")
		_, err := f.pool.Exec(t.Context(), `UPDATE profile SET description=repeat('p',4*1024*1024),updated_at=now() WHERE entity_id=$1`, post)
		require.NoError(t, err)
	case "documents":
		// A complete first page uses the full budget. The extra child
		// overflows on the following page, not on the parent.
		var post uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,response_kind,published_at,published_by)
 VALUES(create_entity_with_profile('post',$1,NULL,'Root',NULL,'Initial.',$2),'text','text',now(),$2) RETURNING id`, source, f.admin).Scan(&post))
		ingestionPost(t, f, post, "Leaf", "Additional text.", "published")
		_, err := f.pool.Exec(t.Context(), `UPDATE profile SET description=repeat('p',4*1024*1024-octet_length(display_name)),updated_at=now() WHERE entity_id=$1`, post)
		require.NoError(t, err)
	}
}

func TestVCKnowledgeCaptureBoundsHiddenWork(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, new(any)))
	rows, err := f.pool.Query(t.Context(), `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,NULL,'Hidden draft '||g,NULL,'Draft.',$2),'text'
 FROM generate_series(1,1200) g RETURNING id`, f.space, f.admin)
	require.NoError(t, err)
	drafts, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::authz_scalar
 WHERE fact_id='draft_filter' AND entity_id=ANY($1::uuid[])`, drafts)
	require.NoError(t, err)
	agent := ingestionAgent(t, f, "expert", "space", &f.space)
	ref := ingestionRefresh(t, f, agent)[0]
	queries := []pgx.TraceQueryStartData{}
	ctx := context.WithValue(t.Context(), ingestionQueriesKey{}, &queries)
	input, err := f.services.vcIngestions.Input(ctx, ref)
	require.ErrorIs(t, err, domain.ErrNotFound, "hidden candidates exhaust a permanent work limit instead of scanning the entire feed")
	require.Empty(t, input.Documents)
	require.LessOrEqual(t, trace.keys.Load(), int32(10))
	authorized, _, _ := measureIngestionPostWork(t, f, queries)
	require.LessOrEqual(t, authorized, float64(999), "hidden keys are charged before materialization")
	var status string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
	require.Equal(t, "failed", status)
	require.Nil(t, ingestionStamp(t, f, agent))
}

func TestVCKnowledgeCaptureBoundsWideFrontier(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
	rows, err := f.pool.Query(t.Context(), `INSERT INTO post(id,content_kind,response_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',$1,NULL,'Parent '||g,NULL,'Content.',$2),'text','text',now(),$2
 FROM generate_series(1,100) g RETURNING id`, source, f.admin)
	require.NoError(t, err)
	parents, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',parent,NULL,'Response '||g,NULL,'Content.',$2),'text',now(),$2
 FROM unnest($1::uuid[]) parent CROSS JOIN generate_series(1,100) g`, parents, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `ANALYZE entity,post`)
	require.NoError(t, err)
	ref := ingestionRefresh(t, f, agent)[0]
	queries := []pgx.TraceQueryStartData{}
	ctx := context.WithValue(t.Context(), ingestionQueriesKey{}, &queries)
	input, err := f.services.vcIngestions.Input(ctx, ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Empty(t, input.Documents)
	authorized, entityWork, postWork := measureIngestionPostWork(t, f, queries)
	require.Equal(t, float64(100), authorized, "the 900-key child lookahead proves overflow before authorizing or materializing 10,000 responses")
	requireKeyProbesCapped(t, f, queries)
	t.Logf("100 parents of 100 responses: %.0f entity rows and %.0f post rows examined, as the planner chose", entityWork, postWork)
	require.Nil(t, ingestionStamp(t, f, agent))
}

func TestVCKnowledgeCaptureCompletesFullBudgetInBatches(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
	// The root, ten parents and 989 leaves use all 1,000 slots.
	for i := range 10 {
		var parent uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,response_kind,published_at,published_by)
 VALUES(create_entity_with_profile('post',$1,NULL,'Parent answer',NULL,'Content.',$2),'text','text',now(),$2) RETURNING id`, source, f.admin).Scan(&parent))
		count := 99
		if i == 0 {
			count = 98
		}
		_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',$1,NULL,'Leaf '||g,NULL,'Content.',$2),'text',now(),$2
 FROM generate_series(1,$3::int) g`, parent, f.admin, count)
		require.NoError(t, err)
	}
	_, err := f.pool.Exec(t.Context(), `ANALYZE entity,post`)
	require.NoError(t, err)
	ref := ingestionRefresh(t, f, agent)[0]
	trace.keys.Store(0)
	input, err := f.services.vcIngestions.Input(t.Context(), ref)
	require.NoError(t, err)
	require.Len(t, input.Documents, 999)
	t.Logf("1,000 counted nodes with 989 leaves: %d post-key queries", trace.keys.Load())
	require.LessOrEqual(t, trace.keys.Load(), int32(5), "an empty tail must not require one query per leaf")
}

func TestVCKnowledgeCaptureExactTextBudget(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',$1,NULL,'Leaf',NULL,repeat('p',65532),$2),'text',now(),$2
 FROM generate_series(1,64) g`, source, f.admin)
	require.NoError(t, err)
	ref := ingestionRefresh(t, f, agent)[0]
	input, err := f.services.vcIngestions.Input(t.Context(), ref)
	require.NoError(t, err, "64 full text posts fit exactly; fixed locators are accounted for separately by the document count")
	require.Len(t, input.Documents, 64)
	var total int
	for _, document := range input.Documents {
		require.NotEmpty(t, document.Source)
		total += len(document.Title) + len(document.Content)
	}
	require.Equal(t, 4<<20, total)
	_, err = f.pool.Exec(t.Context(), `UPDATE profile SET description=description||'x',updated_at=now() WHERE entity_id=$1`, input.Documents[0].ID)
	require.NoError(t, err)
	next, err := f.services.vcIngestions.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Empty(t, next.Documents)
}

type ingestionSpaceWork struct {
	app.SubtreeRepository
	app.VCIngestionRepository
	pages, rows, metadata int
	keys                  int
	visited               map[uuid.UUID]bool
}

func (r *ingestionSpaceWork) ReadSubtreePage(ctx context.Context, q app.SubtreeQuery, after *uuid.UUID, order *string, first int) (*app.SubtreeListing, error) {
	page, err := r.SubtreeRepository.ReadSubtreePage(ctx, q, after, order, first)
	if err == nil && q.ProfileByteLimit > 0 {
		r.pages++
		r.rows += len(page.Rows)
		for _, id := range page.Rows {
			r.visited[id] = true
			if !page.Headers[id].Has("READ") {
				r.metadata++
			}
		}
	}
	return page, err
}

func (r *ingestionSpaceWork) ReadCaptureSpaceKeys(ctx context.Context, parents []uuid.UUID, maxKeys int) ([]uuid.UUID, error) {
	keys, err := r.VCIngestionRepository.ReadCaptureSpaceKeys(ctx, parents, maxKeys)
	if err == nil {
		r.keys++
		for _, id := range keys {
			r.visited[id] = true
		}
	}
	return keys, err
}

func TestVCKnowledgeCaptureBoundsMetadataDescendants(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	// Root + 3 public children + 996 restricted grandchildren. Only four
	// descriptions are eligible but all 1,000 candidate keys cost work.
	var root, child uuid.UUID
	const settings = `{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"allow_platform_support_as_admin":false,"visibility":"active"}`
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),'source-'||gen_random_uuid(),'Public root',
     $1::jsonb||'{"parent_rights_policy":"inherit"}',(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, settings, f.admin).Scan(&root))
	insert := func(n int) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `SELECT create_space_graph($1,'leaf-'||gen_random_uuid(),'Restricted child',
     $3::jsonb||'{"parent_rights_policy":"closed"}',NULL,$2)
     FROM generate_series(1,$4::int)`, child, f.admin, settings, n)
		require.NoError(t, err)
	}
	for range 3 {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,'public-'||gen_random_uuid(),'Public child',
    $3::jsonb||'{"parent_rights_policy":"inherit"}',NULL,$2)`, root, f.admin, settings).Scan(&child))
		insert(332)
	}
	agent := ingestionAgent(t, f, "expert", "space", &root)
	service := f.services.vcIngestions
	reader := *service.Reader
	work := &ingestionSpaceWork{SubtreeRepository: reader.Repository, VCIngestionRepository: service.Repository, visited: map[uuid.UUID]bool{}}
	reader.Repository = work
	service.Reader = &reader
	service.Repository = work

	previous := ingestionRefresh(t, f, agent)[0]
	input, err := service.Input(t.Context(), previous)
	require.NoError(t, err)
	require.Len(t, input.Documents, 4)
	require.Equal(t, 3, work.pages)
	require.Equal(t, 2, work.keys)
	require.Equal(t, 1000, work.rows, "each profile is read at most once")
	require.Equal(t, 996, work.metadata)
	require.Len(t, work.visited, 1000, "all candidate keys share the node budget")
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: previous, Version: 1}))
	stamp := ingestionStamp(t, f, agent)
	require.NotNil(t, stamp)

	insert(1)
	ref := ingestionRefresh(t, f, agent)[0]
	trace.keys.Store(0)
	*work = ingestionSpaceWork{SubtreeRepository: work.SubtreeRepository, VCIngestionRepository: work.VCIngestionRepository, visited: map[uuid.UUID]bool{}}
	next, err := service.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound, "one additional metadata-only candidate exceeds the work limit")
	require.Empty(t, next.Documents)
	require.Equal(t, 2, work.pages)
	require.Equal(t, 2, work.keys)
	require.Len(t, work.visited, 1001, "stop on the first additional key")
	require.Equal(t, 4, work.rows, "overflow stops before loading the excessive frontier")
	require.Zero(t, work.metadata)
	require.Zero(t, trace.keys.Load(), "space overflow must stop before reading posts")
	var status string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
	require.Equal(t, "failed", status)
	require.Equal(t, stamp, ingestionStamp(t, f, agent))
	_, err = service.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Equal(t, 2, work.pages, "a closed attempt cannot repeat the walk")
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
	require.Equal(t, stamp, ingestionStamp(t, f, agent), "late success cannot move the completion clock")
}

func TestVCKnowledgeCapturePagesShallowSpaces(t *testing.T) {
	trace := new(ingestionCaptureTrace)
	f := newDocumentFixture(t, trace)
	var root uuid.UUID
	const settings = `{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}`
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),'source-'||gen_random_uuid(),'Public root',
     $1::jsonb,(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, settings, f.admin).Scan(&root))
	agent := ingestionAgent(t, f, "expert", "space", &root)
	service := f.services.vcIngestions
	reader := *service.Reader
	work := &ingestionSpaceWork{SubtreeRepository: reader.Repository, VCIngestionRepository: service.Repository, visited: map[uuid.UUID]bool{}}
	reader.Repository = work
	service.Reader = &reader
	service.Repository = work
	insert := func(n int) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `SELECT create_space_graph($1,'leaf-'||gen_random_uuid(),'Public child',
     $3::jsonb,NULL,$2) FROM generate_series(1,$4::int)`, root, f.admin, settings, n)
		require.NoError(t, err)
	}
	insert(500)
	previous := ingestionRefresh(t, f, agent)[0]
	input, err := service.Input(t.Context(), previous)
	require.NoError(t, err, "root plus 500 empty direct children fits the shared budget")
	require.Len(t, input.Documents, 501)
	require.Len(t, work.visited, 501)
	require.Equal(t, 2, work.pages, "one root read and one batched child profile read")
	require.Equal(t, 2, work.keys, "discover children and check all empty branches together")
	require.NotEmpty(t, input.KnowledgeRevision)
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: previous, Version: 1}))

	insert(499)
	ref := ingestionRefresh(t, f, agent)[0]
	*work = ingestionSpaceWork{SubtreeRepository: work.SubtreeRepository, VCIngestionRepository: work.VCIngestionRepository, visited: map[uuid.UUID]bool{}}
	trace.keys.Store(0)
	full, err := service.Input(t.Context(), ref)
	require.NoError(t, err, "root plus 999 empty direct children uses exactly 1,000 candidates")
	require.Len(t, full.Documents, 1000)
	require.Len(t, work.visited, 1000)
	require.Equal(t, 2, work.pages)
	require.Equal(t, 2, work.keys)
	require.Equal(t, 1000, work.rows, "materialize each profile once")
	require.NotEqual(t, input.KnowledgeRevision, full.KnowledgeRevision)
	require.EqualValues(t, 1, trace.keys.Load(), "empty post feeds are checked together even with no remaining candidate budget")
	seen := make(map[uuid.UUID]bool, len(full.Documents))
	for _, document := range full.Documents {
		require.False(t, seen[document.ID], "frontiers cannot duplicate documents")
		seen[document.ID] = true
		require.Equal(t, "space", document.Type)
	}
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
	stamp := ingestionStamp(t, f, agent)
	require.NotNil(t, stamp)

	room := convRoom(t, f.pool, f.member, f.admin, false)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, agent, room)
	require.NoError(t, err)
	invocations := f.services.vcInvocations
	invocations.Ingestions = &service
	question := convImportedText(t, f.pool, room, f.member, 1, "What does the source say?")
	payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{agent}})
	require.NoError(t, err)
	require.NoError(t, invocations.Handle(t.Context(), app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
	questionRef := app.VCInvocationRef{InvocationID: app.VCInvocationID(question, agent), MessageID: question}
	for range 2 {
		*work = ingestionSpaceWork{SubtreeRepository: work.SubtreeRepository, VCIngestionRepository: work.VCIngestionRepository, visited: map[uuid.UUID]bool{}}
		trace.keys.Store(0)
		admitted, err := invocations.Input(t.Context(), questionRef)
		require.NoError(t, err)
		require.Equal(t, full.KnowledgeRevision, admitted.KnowledgeRevision)
		require.Equal(t, 2, work.pages, "linked questions and retries materialize the snapshot in batches")
		require.Equal(t, 2, work.keys)
		require.Equal(t, 1000, work.rows)
		require.EqualValues(t, 1, trace.keys.Load())
	}

	// The key probe reads only which spaces a parent has, so these rows are made without the creator's roles,
	// which are what makes thousands of spaces slow to create.
	grow := func(parent uuid.UUID, n int) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `SELECT create_space_graph($1,'more-'||gen_random_uuid(),'Public child',
     $3::jsonb,NULL,$2,p_creator_roles=>false) FROM generate_series(1,$4::int)`, parent, f.admin, settings, n)
		require.NoError(t, err)
	}
	// Unrelated spaces under another root, so the planner chooses as it would in a table that is not all one parent.
	var other uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),'other-'||gen_random_uuid(),'Other root',
     $1::jsonb,(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, settings, f.admin).Scan(&other))
	grow(other, 2000)
	// Both parents overflow the budget. The probe returns at most one key past it and the capture is refused.
	// How many rows the probe reads to find those keys is the planner's choice, so that count is only logged.
	for _, overflowing := range []struct {
		name     string
		children int
	}{
		{name: "just over the budget", children: 1001},
		{name: "wide parent", children: 4000},
	} {
		t.Run(overflowing.name, func(t *testing.T) {
			var spaces int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='space'`, root).Scan(&spaces))
			grow(root, overflowing.children-spaces)
			// Log the rows read on a maintained table: statistics and visibility map current, as routine vacuuming keeps them.
			_, err := f.pool.Exec(t.Context(), `VACUUM (ANALYZE) entity`)
			require.NoError(t, err)
			overflow := ingestionRefresh(t, f, agent)[0]
			*work = ingestionSpaceWork{SubtreeRepository: work.SubtreeRepository, VCIngestionRepository: work.VCIngestionRepository, visited: map[uuid.UUID]bool{}}
			trace.keys.Store(0)
			queries := []pgx.TraceQueryStartData{}
			captureCtx := context.WithValue(t.Context(), ingestionQueriesKey{}, &queries)
			next, err := service.Input(captureCtx, overflow)
			require.ErrorIs(t, err, domain.ErrNotFound)
			require.Empty(t, next.Documents)
			require.Len(t, work.visited, 1001, "probe only the first excessive candidate")
			require.Equal(t, 1, work.pages, "refuse overflow before loading child profiles")
			require.Equal(t, 1, work.keys)
			require.Len(t, queries, 1, "overflow only reads the bounded space keys")
			requireKeyProbesCapped(t, f, queries)
			require.Zero(t, trace.keys.Load(), "space overflow stops before post capture")
			var status string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, overflow.InvocationID).Scan(&status))
			require.Equal(t, "failed", status)
			require.Equal(t, stamp, ingestionStamp(t, f, agent))
		})
	}
}
