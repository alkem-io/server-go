package graphql_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const auditEntriesDocument = `query($subject:UUID,$initiator:UUID,$category:String,$from:DateTime,$to:DateTime,$first:Int,$after:String){
 auditEntries(subject:$subject,initiator:$initiator,category:$category,from:$from,to:$to,first:$first,after:$after){
  totalCount edges{cursor node{id category action payload initiator{id} subject{id} subjectId createdAt}} pageInfo{hasNextPage endCursor}}}`

type auditPage struct {
	AuditEntries struct {
		TotalCount int
		Edges      []struct {
			Node struct {
				ID        uuid.UUID
				Category  string
				Payload   map[string]any
				Initiator *struct{ ID uuid.UUID }
				Subject   *struct{ ID uuid.UUID }
				SubjectID *uuid.UUID
			}
		}
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
	}
}

// auditEntries: PLATFORM_AUDIT_READ on the platform, the four filters, the category's
// pii_keys masked without READ_USER_PII on the subject, and a keyset walk newest first.
func TestAuditEntriesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	f.server = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{AuditRead: &app.AuditReadService{Repo: f.store, Reader: f.store}}}}), true, false)
	auditor, _ := inviteUser(t, f.pool, "Auditor")
	f.hold(t, auditor, entity.PlatformID, "audit-reader")
	base := time.Now().Add(-time.Hour).UTC()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO audit_entry(category,action,initiator_id,subject_id,outcome,payload,created_at)
 SELECT 'email_change','email_change',$1::uuid,$2::uuid,'requested',jsonb_build_object('old_email','old@example.test','new_email','new@example.test','n',g),$4::timestamptz+make_interval(secs=>g)
 FROM generate_series(1,12) g
 UNION ALL SELECT 'platform_operations','role_assigned',$3::uuid,$2::uuid,NULL,'{"role":"support"}',$4::timestamptz+make_interval(secs=>100)`, f.subject, f.hidden, f.admin, base)
	require.NoError(t, err)
	ask := func(t *testing.T, viewer uuid.UUID, variables map[string]any) (auditPage, profileAnswer) {
		t.Helper()
		answer, _ := f.ask(t, &viewer, auditEntriesDocument, variables)
		var data auditPage
		if len(answer.Data) > 0 && string(answer.Data) != "null" {
			require.NoError(t, json.Unmarshal(answer.Data, &data))
		}
		return data, answer
	}

	t.Run("filters", func(t *testing.T) {
		for name, c := range map[string]struct {
			variables map[string]any
			total     int
		}{
			"subject":    {map[string]any{"subject": f.hidden}, 13},
			"initiator":  {map[string]any{"initiator": f.admin}, 1},
			"category":   {map[string]any{"subject": f.hidden, "category": "email_change"}, 12},
			"date range": {map[string]any{"subject": f.hidden, "from": base.Add(5 * time.Second), "to": base.Add(9 * time.Second)}, 4},
		} {
			data, answer := ask(t, auditor, c.variables)
			require.Empty(t, answer.Errors, name)
			require.Equal(t, c.total, data.AuditEntries.TotalCount, name)
			require.Equal(t, 3, answer.Extensions.SQL, "SET, AuditEntriesPage and one face page")
		}
	})

	t.Run("no face selected reads no face page; stored nulls stay null", func(t *testing.T) {
		answer, _ := f.ask(t, &auditor, `query($i:UUID){auditEntries(initiator:$i){edges{node{outcome initiatorRole correlationId}}}}`,
			map[string]any{"i": f.admin})
		require.Empty(t, answer.Errors)
		require.JSONEq(t, `{"auditEntries":{"edges":[{"node":{"outcome":null,"initiatorRole":null,"correlationId":null}}]}}`, string(answer.Data))
		require.Equal(t, 2, answer.Extensions.SQL, "SET and AuditEntriesPage")
	})

	t.Run("faces only for the selected roles", func(t *testing.T) {
		_, err := f.pool.Exec(t.Context(), `INSERT INTO audit_entry(category,action,initiator_id,subject_id) VALUES('platform_operations','self_check',$1,$1)`, f.subject)
		require.NoError(t, err)
		// an effective actor equal to the subject, the initiator distinct: only the selected roles' ids are faced
		_, err = f.pool.Exec(t.Context(), `INSERT INTO audit_entry(category,action,initiator_id,effective_actor_id,subject_id) VALUES('platform_operations','acted_for',$1,$2,$2)`, f.admin, f.operator)
		require.NoError(t, err)
		answer, _ := f.ask(t, &auditor, `query($s:UUID){auditEntries(subject:$s,category:"platform_operations"){edges{node{subject{id} initiator{id}}}}}`, map[string]any{"s": f.operator})
		require.Empty(t, answer.Errors)
		require.Contains(t, string(answer.Data), f.admin.String())
		require.Equal(t, 3, answer.Extensions.SQL, "subject and initiator selected; the effective actor sharing the subject's id is not faced")
		for _, node := range []string{`subject{id}`, `initiator{id}`} {
			answer, _ := f.ask(t, &auditor, `query($s:UUID){auditEntries(subject:$s){edges{node{`+node+`}}}}`, map[string]any{"s": f.subject})
			require.Empty(t, answer.Errors)
			require.Contains(t, string(answer.Data), f.subject.String(), node)
			require.Equal(t, 3, answer.Extensions.SQL, "SET, the page and one face page for %s alone, though the id fills both roles", node)
		}
		// both selected over one id: one page row carries both projections (readNamedFaces), no second page
		answer, _ = f.ask(t, &auditor, `query($s:UUID){auditEntries(subject:$s){edges{node{subject{id} initiator{id}}}}}`, map[string]any{"s": f.subject})
		require.Empty(t, answer.Errors)
		require.Equal(t, 3, answer.Extensions.SQL)
		// the widened union projection keeps each leaf under its own verdict: the auditor holds no READ_USER_PII on the
		// initiator, so its email stays refused however the row was projected
		answer, _ = f.ask(t, &auditor, `query($s:UUID){auditEntries(subject:$s){edges{node{subject{id} initiator{id ... on User{email}}}}}}`, map[string]any{"s": f.subject})
		require.NotContains(t, string(answer.Data), "@", "no email answered")
		require.Equal(t, 3, answer.Extensions.SQL)
	})

	t.Run("each category as declared, before the count", func(t *testing.T) {
		data, answer := ask(t, auditor, map[string]any{"category": "email_change"})
		require.Empty(t, answer.Errors)
		require.Zero(t, data.AuditEntries.TotalCount, "email_change declares subject_required: no rows without a subject filter")
	})

	t.Run("pii masked without READ_USER_PII on the subject", func(t *testing.T) {
		data, answer := ask(t, auditor, map[string]any{"subject": f.hidden, "category": "email_change", "first": 1})
		require.Empty(t, answer.Errors)
		node := data.AuditEntries.Edges[0].Node
		require.Nil(t, node.Payload["old_email"])
		require.Nil(t, node.Payload["new_email"])
		require.Contains(t, node.Payload, "old_email", "the key stays, its value masked")
		require.EqualValues(t, 12, node.Payload["n"], "undeclared keys are kept, newest first")
		require.Equal(t, f.hidden, *node.SubjectID)
		require.NotNil(t, node.Subject, "the subject answers as its Node face")
		require.Equal(t, f.hidden, node.Subject.ID)
		f.hold(t, auditor, entity.PlatformID, "users-admin")
		data, _ = ask(t, auditor, map[string]any{"subject": f.hidden, "category": "email_change", "first": 1})
		require.Equal(t, "old@example.test", data.AuditEntries.Edges[0].Node.Payload["old_email"])
		require.Equal(t, f.subject, data.AuditEntries.Edges[0].Node.Initiator.ID)
	})

	t.Run("keyset walk", func(t *testing.T) {
		seen := map[uuid.UUID]bool{}
		var after *string
		for {
			data, answer := ask(t, auditor, map[string]any{"subject": f.hidden, "first": 5, "after": after})
			require.Empty(t, answer.Errors)
			require.Equal(t, 13, data.AuditEntries.TotalCount)
			for _, edge := range data.AuditEntries.Edges {
				require.False(t, seen[edge.Node.ID], "each entry once")
				seen[edge.Node.ID] = true
			}
			if after = data.AuditEntries.PageInfo.EndCursor; !data.AuditEntries.PageInfo.HasNextPage {
				break
			}
		}
		require.Len(t, seen, 13)
		past, answer := ask(t, auditor, map[string]any{"subject": f.hidden, "first": 5, "after": after})
		require.Empty(t, answer.Errors)
		require.Empty(t, past.AuditEntries.Edges)
		require.Equal(t, 13, past.AuditEntries.TotalCount, "an empty continuation keeps the total")
	})

	t.Run("refusals and fail closed", func(t *testing.T) {
		for _, variables := range []map[string]any{{"subject": f.hidden, "first": 0}, {"subject": f.hidden, "after": "not-a-cursor"}} {
			_, answer := ask(t, auditor, variables)
			require.Equal(t, "VALIDATION", answer.Errors[0].Extensions.Code, "%v", variables)
		}
		odd := uuid.New() // a payload that is not an object cannot be masked: the read fails closed, never unmasked
		_, err := f.pool.Exec(t.Context(), `INSERT INTO audit_entry(category,action,subject_id,correlation_id,payload) VALUES('email_change','email_change',$1,$1,'[]')`, odd)
		require.NoError(t, err)
		_, answer := ask(t, auditor, map[string]any{"subject": odd})
		require.Equal(t, "INTERNAL", answer.Errors[0].Extensions.Code)
		for _, c := range []struct{ breaks, restores string }{
			{`ALTER TABLE audit_entry RENAME TO audit_entry_broken`, `ALTER TABLE audit_entry_broken RENAME TO audit_entry`},
			{`ALTER TABLE profile RENAME COLUMN tagline TO tagline_broken`, `ALTER TABLE profile RENAME COLUMN tagline_broken TO tagline`},
		} {
			_, err := f.pool.Exec(t.Context(), c.breaks)
			require.NoError(t, err)
			broken, _ := f.ask(t, &auditor, `query($s:UUID){auditEntries(subject:$s){edges{node{id initiator{about{tagline}}}}}}`, map[string]any{"s": f.hidden})
			_, restore := f.pool.Exec(t.Context(), c.restores)
			require.NoError(t, restore)
			require.NotEmpty(t, broken.Errors, c.breaks)
			require.Equal(t, "INTERNAL", broken.Errors[0].Extensions.Code, c.breaks)
		}
	})

	t.Run("without PLATFORM_AUDIT_READ", func(t *testing.T) {
		_, answer := ask(t, f.member, map[string]any{"subject": f.hidden})
		require.Len(t, answer.Errors, 1)
		require.Equal(t, "FORBIDDEN", answer.Errors[0].Extensions.Code)
	})
}

// countingProvider counts the provider pages each operation reads.
type countingProvider struct {
	*kratos.Client
	calls atomic.Int64
}

func (p *countingProvider) ListIdentities(ctx context.Context, token string, size int) ([]identity.ProviderIdentity, string, error) {
	p.calls.Add(1)
	return p.Client.ListIdentities(ctx, token, size)
}

type identitiesPage struct {
	Identities struct {
		Edges []struct {
			Cursor string
			Node   struct {
				ID                  uuid.UUID
				Email               string
				FirstName, LastName *string
				CreatedAt           time.Time
				VerificationStatus  string
				IsVerified          bool
			}
		}
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
	}
}

// identities against a live Kratos: the provider's listing filtered by verification, read page by page until first matches
// and a lookahead are found or the listing ends (#237: no window of provider pages ends a page short), (token, offset)
// positions, PLATFORM_USERS_ADMIN, and UNAVAILABLE without the provider.
func TestIdentitiesOverHTTP(t *testing.T) {
	// Serial: it starts a Kratos container.
	f := newProfileFixture(t)
	provider := testkit.KratosCapture(t)
	client := kratos.NewClient(provider.AdminURL, provider.PublicURL)
	counted := &countingProvider{Client: client}
	server := func(p interface {
		ListIdentities(context.Context, string, int) ([]identity.ProviderIdentity, string, error)
	}) http.Handler {
		return graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
			Resolvers: &resolver.Resolver{Svc: &app.Services{IdentityRead: &app.IdentityReadService{Access: f.store.Credentials(), Provider: p}}}}), true, false)
	}
	live := server(counted)
	const batches, providerPage = 4, 250
	createIdentities(t, provider.AdminURL, batches, providerPage)
	// Imported identities can lack the name required by today's registration schema.
	unnamed, err := provider.Owner.Exec(t.Context(), `UPDATE identities SET traits=traits::jsonb-'name'
	  WHERE traits::jsonb#>>'{name,first}'='Historical'`)
	require.NoError(t, err)
	require.EqualValues(t, batches*(providerPage-1), unnamed.RowsAffected())
	var order []uuid.UUID
	pages := 0
	for token := ""; ; {
		rows, next, err := client.ListIdentities(t.Context(), token, 0)
		require.NoError(t, err)
		pages++
		for _, row := range rows {
			order = append(order, row.ID)
		}
		if token = next; token == "" {
			break
		}
	}
	require.Len(t, order, batches*providerPage)
	unverify := func(t *testing.T, ids ...uuid.UUID) {
		t.Helper()
		ids = append(make([]uuid.UUID, 0, len(ids)), ids...) // never NULL: none unverified is an empty set
		_, err := provider.Owner.Exec(t.Context(), `UPDATE identity_verifiable_addresses SET verified=(identity_id<>ALL($1)),
 status=CASE WHEN identity_id=ANY($1) THEN 'pending' ELSE 'completed' END`, ids)
		require.NoError(t, err)
	}
	ask := func(t *testing.T, h http.Handler, viewer uuid.UUID, variables map[string]any) (identitiesPage, profileAnswer, int64) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": `query($v:IdentityVerificationFilter,$first:Int,$after:String){identities(verification:$v,first:$first,after:$after){
 edges{cursor node{id email firstName lastName createdAt verificationStatus isVerified}} pageInfo{hasNextPage endCursor}}}`, "variables": variables})
		require.NoError(t, err)
		before := counted.calls.Load()
		answer := serve(t, h, viewer, body)
		var data identitiesPage
		if len(answer.Data) > 0 && string(answer.Data) != "null" {
			require.NoError(t, json.Unmarshal(answer.Data, &data))
		}
		return data, answer, counted.calls.Load() - before
	}
	named := 0
	walk := func(t *testing.T, verification string, first int) (ids []uuid.UUID, operations int, more []bool) {
		t.Helper()
		var after *string
		for {
			data, answer, calls := ask(t, live, f.operator, map[string]any{"v": verification, "first": first, "after": after})
			require.Empty(t, answer.Errors)
			require.Equal(t, 2, answer.Extensions.SQL, "SET and the admission; no SQL read beyond it")
			require.LessOrEqual(t, calls, int64(pages), "no operation reads a provider page twice")
			operations++
			for _, edge := range data.Identities.Edges {
				ids = append(ids, edge.Node.ID)
				require.NotEmpty(t, edge.Node.Email)
				require.False(t, edge.Node.CreatedAt.IsZero())
				if edge.Node.FirstName != nil && verification == "ALL" {
					require.Equal(t, "Last", *edge.Node.LastName)
					named++
				}
				if verification == "UNVERIFIED" {
					require.Equal(t, "pending", edge.Node.VerificationStatus)
					require.False(t, edge.Node.IsVerified)
				}
			}
			if n := len(data.Identities.Edges); n > 0 {
				more = append(more, data.Identities.PageInfo.HasNextPage)
				require.NotNil(t, data.Identities.PageInfo.EndCursor)
				require.Equal(t, data.Identities.Edges[n-1].Cursor, *data.Identities.PageInfo.EndCursor, "the cursor is the last edge served")
			} else {
				require.Nil(t, data.Identities.PageInfo.EndCursor, "a page without edges has no end cursor")
			}
			if !data.Identities.PageInfo.HasNextPage {
				return ids, operations, more
			}
			require.Len(t, data.Identities.Edges, first, "a page with a next page is full")
			after = data.Identities.PageInfo.EndCursor
		}
	}

	t.Run("unverified past the first provider pages", func(t *testing.T) {
		targets := []uuid.UUID{order[2*providerPage+10], order[2*providerPage+100], order[3*providerPage+5]}
		unverify(t, targets...)
		first, answer, _ := ask(t, live, f.operator, map[string]any{"v": "UNVERIFIED", "first": 1})
		require.Empty(t, answer.Errors)
		require.Len(t, first.Identities.Edges, 1, "the first match two provider pages in, never an empty page")
		require.Equal(t, targets[0], first.Identities.Edges[0].Node.ID)
		require.True(t, first.Identities.PageInfo.HasNextPage)
		require.NotNil(t, first.Identities.PageInfo.EndCursor)
		three, answer, calls := ask(t, live, f.operator, map[string]any{"v": "UNVERIFIED", "first": 3})
		require.Empty(t, answer.Errors)
		require.Len(t, three.Identities.Edges, 3, "3 of 1000 identities match: first 3 gets all three in one request")
		require.False(t, three.Identities.PageInfo.HasNextPage)
		require.EqualValues(t, pages, calls, "the request reads the listing to its end for the lookahead")
		ids, _, _ := walk(t, "UNVERIFIED", 1)
		require.Equal(t, targets, ids, "each unverified identity once, in the provider's order")
	})

	t.Run("served cursors with gaps and a rejected tail", func(t *testing.T) {
		// Matches with misses between them, across provider pages, then 399 misses to the end.
		targets := []uuid.UUID{order[3], order[5], order[providerPage+10], order[providerPage+11], order[2*providerPage+100]}
		unverify(t, targets...)
		assertServedCursors(t, targets, []int{1, 2, 3}, func(first int, after *string) chunkPage {
			data, answer, _ := ask(t, live, f.operator, map[string]any{"v": "UNVERIFIED", "first": first, "after": after})
			require.Empty(t, answer.Errors)
			page := chunkPage{Edges: make([]chunkEdge, 0, len(data.Identities.Edges))}
			for _, edge := range data.Identities.Edges {
				page.Edges = append(page.Edges, chunkEdge{Cursor: edge.Cursor, Node: struct{ ID uuid.UUID }{edge.Node.ID}})
			}
			page.PageInfo.HasNextPage, page.PageInfo.EndCursor = data.Identities.PageInfo.HasNextPage, data.Identities.PageInfo.EndCursor
			return page
		})
	})

	t.Run("all-miss walk", func(t *testing.T) {
		unverify(t)
		ids, operations, _ := walk(t, "UNVERIFIED", 1)
		require.Empty(t, ids)
		require.Equal(t, 1, operations, "one operation reads the listing to its end")
	})

	t.Run("final-page lookahead", func(t *testing.T) {
		last := order[len(order)-3:]
		unverify(t, last...)
		ids, _, more := walk(t, "UNVERIFIED", 1)
		require.Equal(t, last, ids)
		require.Equal(t, []bool{true, true, false}, more, "a remaining match keeps the walk going with no provider token")
	})

	t.Run("ALL walked to the end is the provider's listing", func(t *testing.T) {
		unverify(t)
		ids, _, _ := walk(t, "ALL", 100)
		require.Equal(t, order, ids)
		require.Equal(t, batches, named, "the trait names, one named identity per batch")
		verified, _, _ := walk(t, "VERIFIED", 100)
		require.True(t, slices.Equal(order, verified))
	})

	t.Run("refusals", func(t *testing.T) {
		garbage := base64.RawURLEncoding.EncodeToString([]byte(`{"token":"not-a-provider-token","offset":0}`))
		unreachable := server(kratos.NewClient("http://127.0.0.1:1", "http://127.0.0.1:1"))
		malformed := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `not-a-link; rel="next"`)
			_, _ = w.Write([]byte(`[]`))
		})
		first := map[string]any{"v": "ALL", "first": 1}
		for _, c := range []struct {
			name      string
			h         http.Handler
			viewer    uuid.UUID
			variables map[string]any
			code      string
		}{
			{"first 0", live, f.operator, map[string]any{"v": "ALL", "first": 0}, "VALIDATION"},
			{"not a cursor", live, f.operator, map[string]any{"v": "ALL", "first": 1, "after": "not-a-cursor"}, "VALIDATION"},
			{"a cursor the provider refuses", live, f.operator, map[string]any{"v": "ALL", "first": 1, "after": garbage}, "VALIDATION"},
			{"no PLATFORM_USERS_ADMIN", live, f.member, first, "FORBIDDEN"},
			{"the provider unreachable", unreachable, f.operator, first, "UNAVAILABLE"},
			{"a malformed provider page", server(kratos.NewClient(malformed, malformed)), f.operator, first, "UNAVAILABLE"},
			{"provider 404", server(kratos.NewClient(upstream(t, status(http.StatusNotFound)), "")), f.operator, first, "UNAVAILABLE"},
			{"provider 409", server(kratos.NewClient(upstream(t, status(http.StatusConflict)), "")), f.operator, first, "UNAVAILABLE"},
			{"provider 400 without a caller cursor", server(kratos.NewClient(upstream(t, status(http.StatusBadRequest)), "")), f.operator, first, "UNAVAILABLE"},
		} {
			_, answer, _ := ask(t, c.h, c.viewer, c.variables)
			require.Len(t, answer.Errors, 1, c.name)
			require.Equal(t, c.code, answer.Errors[0].Extensions.Code, "%s: one public cause", c.name)
		}
		_, answer, _ := ask(t, live, f.operator, map[string]any{"v": nil, "first": 1})
		require.Empty(t, answer.Errors, "an explicit null verification is the default ALL")
	})
}

func serve(t *testing.T, h http.Handler, viewer uuid.UUID, body []byte) profileAnswer {
	t.Helper()
	request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: viewer, Effective: viewer}),
		http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	var answer profileAnswer
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
	return answer
}

// createIdentities creates batches of page identities at the provider in its batch API, each address verified and the
// first of each batch named.
func createIdentities(t *testing.T, adminURL string, batches, page int) {
	t.Helper()
	for batch := range batches {
		creates := make([]map[string]any, 0, page)
		for i := range page {
			email := fmt.Sprintf("identity-%d-%d-%s@example.test", batch, i, uuid.NewString()[:6])
			traits := map[string]any{"email": email, "accepted_terms": true,
				"name": map[string]any{"first": "Historical", "last": "Record"}}
			if i == 0 {
				traits["name"] = map[string]any{"first": "First", "last": "Last"}
			}
			creates = append(creates, map[string]any{"create": map[string]any{"schema_id": "default", "traits": traits,
				"verifiable_addresses": []map[string]any{{"value": email, "verified": true, "via": "email", "status": "completed"}}}})
		}
		body, err := json.Marshal(map[string]any{"identities": creates})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, adminURL+"/admin/identities", bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)
	}
}

// upstream is a stand-in identity provider for one refusal case, closed with the test.
func upstream(t *testing.T, handler http.HandlerFunc) string {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}
