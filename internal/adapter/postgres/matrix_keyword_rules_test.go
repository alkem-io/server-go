package postgres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A person's keyword rules through the Matrix push rule routes (#375): a new rule is the most important unless before
// or after places it, before winning over after; a changed rule keeps its place and its enabled state; an anchor that
// is not one of the person's keyword rules is not found; a rule id of the server's or with a slash is refused; and a
// person keeps at most 100 rules of at most 255 characters each (the user's consent of 2026-12-30).
func TestMatrixKeywordRulesKeepOrderStateAndCap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	owner, _, _ := creationTestActors(t, pool)
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: matrixclient.MatrixIDs{Server: "keywords.test", System: system}},
		Tokens: tokens, Logger: zap.NewNop(), MaxRequestBytes: 65536, RoomTags: store, Preferences: store, Deliveries: store}
	router := chi.NewRouter()
	router.Route("/_matrix/client", routes.ConversationStrictRoutes(store, nil))
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		actorCtx := conversationCreateActor(ctx, owner)
		identity, _ := app.MessageIdentityFrom(actorCtx)
		identity.DeviceID = "keywords-fixture"
		actorCtx = app.WithMessageIdentity(actorCtx, identity)
		actorCtx = matrixclient.WithSession(actorCtx, matrixclient.Session{ActorID: owner, DeviceID: identity.DeviceID, Authority: identity.Authority})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(actorCtx, method, "/_matrix/client/v3/pushrules/"+path, strings.NewReader(body)))
		require.Equal(t, status, w.Code, "%s %s: %s", method, path, w.Body)
		return w.Body.Bytes()
	}
	keyword := func(pattern string) string { return fmt.Sprintf(`{"pattern":%q,"actions":["notify"]}`, pattern) }
	type rule struct {
		ID      string `json:"rule_id"`
		Pattern string `json:"pattern"`
		Enabled bool   `json:"enabled"`
	}
	owned := func() (ids []string, rules map[string]rule) {
		t.Helper()
		var all struct {
			Global struct{ Content []rule }
		}
		require.NoError(t, json.Unmarshal(request(http.MethodGet, "", "", http.StatusOK), &all))
		rules = map[string]rule{}
		for _, r := range all.Global.Content {
			if !strings.HasPrefix(r.ID, ".") {
				ids, rules[r.ID] = append(ids, r.ID), r
			}
		}
		return ids, rules
	}

	request(http.MethodPut, "global/content/a", keyword("alpha"), http.StatusOK)
	request(http.MethodPut, "global/content/b", keyword("beta"), http.StatusOK)
	order, _ := owned()
	require.Equal(t, []string{"b", "a"}, order, "a new rule is the most important")
	request(http.MethodPut, "global/content/c?after=b", keyword("gamma"), http.StatusOK)
	request(http.MethodPut, "global/content/d?before=a&after=b", keyword("delta"), http.StatusOK)
	order, _ = owned()
	require.Equal(t, []string{"b", "c", "d", "a"}, order, "after places a rule, and before wins over after")
	request(http.MethodPut, "global/content/e?before=missing", keyword("epsilon"), http.StatusNotFound)
	request(http.MethodPut, "global/content/e?after=.m.rule.contains_user_name", keyword("epsilon"), http.StatusNotFound)
	order, _ = owned()
	require.Equal(t, []string{"b", "c", "d", "a"}, order, "an unknown anchor stores nothing")

	request(http.MethodPut, "global/content/c/enabled", `{"enabled":false}`, http.StatusOK)
	request(http.MethodPut, "global/content/c", keyword("gamma ray"), http.StatusOK)
	order, rules := owned()
	require.Equal(t, []string{"b", "c", "d", "a"}, order, "a changed rule keeps its place")
	require.Equal(t, rule{ID: "c", Pattern: "gamma ray", Enabled: false}, rules["c"], "and its enabled state")
	request(http.MethodPut, "global/content/c?before=b", keyword("gamma"), http.StatusOK)
	order, rules = owned()
	require.Equal(t, []string{"c", "b", "d", "a"}, order, "an anchor moves a changed rule")
	require.False(t, rules["c"].Enabled)

	for _, id := range []string{".mine", url.PathEscape(`back\slash`)} {
		request(http.MethodPut, "global/content/"+id, keyword("refused"), http.StatusBadRequest)
	}
	request(http.MethodPut, "global/content/long", keyword(strings.Repeat("é", 256)), http.StatusRequestEntityTooLarge)
	request(http.MethodPut, "global/content/long", keyword(strings.Repeat("é", 255)), http.StatusOK)
	order, _ = owned()
	for i := len(order); i < 100; i++ {
		request(http.MethodPut, fmt.Sprintf("global/content/k%d", i), keyword(fmt.Sprintf("word%d", i)), http.StatusOK)
	}
	require.Contains(t, string(request(http.MethodPut, "global/content/extra", keyword("extra"), http.StatusRequestEntityTooLarge)), "M_TOO_LARGE",
		"a 101st keyword rule is refused")
	request(http.MethodPut, "global/content/a", keyword("alpha again"), http.StatusOK) // a change at the cap still works
	order, rules = owned()
	require.Len(t, order, 100)
	require.Equal(t, "alpha again", rules["a"].Pattern)
	request(http.MethodDelete, "global/content/extra", "", http.StatusNotFound)
	request(http.MethodDelete, "global/content/a", "", http.StatusOK)
	request(http.MethodPut, "global/content/extra", keyword("extra"), http.StatusOK)
}
