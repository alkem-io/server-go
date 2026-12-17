package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Both entries of a second-factor reset name the platform role it was made under.
func TestSecondFactorResetNamesTheAuthorisingRoleOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	f := newDocumentFixture(t)
	provider := testkit.KratosCapture(t)
	f.services.SupportReset = &app.SecondFactorResetService{
		Repository: f.store, Provider: kratos.NewClient(provider.AdminURL, provider.PublicURL),
		RevokeProviderSessions: func(context.Context, uuid.UUID) error { return nil },
	}
	const reset = `mutation($user:UUID!){adminResetUserSecondFactor(resetData:{userID:$user,invalidatePassword:false}){sessionsRevoked}}`
	for role, want := range map[string]string{"support": "platform_support", "users-admin": "platform_users_admin"} {
		operator, member := roleAuditUser(t, f, role), roleAuditUser(t, f)
		email := "reset-" + uuid.NewString() + "@example.test"
		response, err := http.Post(provider.AdminURL+"/admin/identities", "application/json", strings.NewReader(fmt.Sprintf(`{"schema_id":"default",
 "traits":{"email":%q,"accepted_terms":true,"name":{"first":"Reset","last":"Member"}}}`, email)))
		require.NoError(t, err)
		var identity struct{ ID uuid.UUID }
		require.NoError(t, json.NewDecoder(response.Body).Decode(&identity))
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusCreated, response.StatusCode)
		_, err = f.pool.Exec(t.Context(), `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, member, identity.ID.String())
		require.NoError(t, err)

		var result any
		require.Empty(t, f.call(t, operator, reset, map[string]any{"user": member}, &result))
		entries := roleAuditEntries(t, f, member, "authentication")
		require.Len(t, entries, 2, role)
		for i, action := range []string{"second_factor_reset_started", "second_factor_reset_completed"} {
			require.Equal(t, action, entries[i].Action, role)
			require.Equal(t, want, entries[i].Role, role)
			require.Equal(t, operator, entries[i].Initiator, role)
		}
	}
}

// formResponseAuditEntry is one audit_entry row written about a deleted post.
type formResponseAuditEntry struct {
	Category, Action, Outcome, Role string
	Payload                         json.RawMessage
}

// A deleted form response is audited only when an owning platform role moderated it.
func TestFormResponseDeletionIsAuditedOnlyUnderAPlatformRoleOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	ctx := t.Context()
	tag, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
 WHERE entity_id=$1 AND fact_id='allow_platform_support_as_admin'`, f.space)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())

	question := uuid.New()
	form, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("form", "Moderated form", map[string]any{
		"response_defaults": map[string]any{"title": "Feedback", "questions": []any{
			map[string]any{"id": question, "prompt": "How was it?", "type": "short_text", "required": true},
		}},
		"response_policy": map[string]any{"read": "all", "who": "members", "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	answer := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "members"}, nil)
	node := answer["nodes"].([]any)[0].(map[string]any)
	delete(node, "profile")
	node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{map[string]any{"questionID": question, "text": "Good"}}}}

	// respond makes a space member holding the platform roles and submits one response as it.
	respond := func(t *testing.T, platformRoles ...string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		author := roleAuditUser(t, f, platformRoles...)
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, author, f.space)
		require.NoError(t, err)
		response, codes := postControlsCreate(t, f, author, form, answer)
		require.Empty(t, codes)
		return author, response
	}
	remove := func(t *testing.T, actor, post uuid.UUID) []formResponseAuditEntry {
		t.Helper()
		var data any
		require.Empty(t, f.call(t, actor, `mutation($id:UUID!){deletePost(id:$id){deletedId}}`, map[string]any{"id": post}, &data))
		rows, err := f.pool.Query(ctx, `SELECT category,action,outcome,coalesce(initiator_role,''),payload
 FROM audit_entry WHERE subject_id=$1 ORDER BY created_at,id`, post)
		require.NoError(t, err)
		entries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[formResponseAuditEntry])
		require.NoError(t, err)
		return entries
	}
	moderated := func(t *testing.T, role string, entries []formResponseAuditEntry) {
		t.Helper()
		require.Len(t, entries, 1)
		require.Equal(t, formResponseAuditEntry{Category: "platform_resource", Action: "delete_form_response",
			Outcome: "resource_deleted", Role: role, Payload: entries[0].Payload}, entries[0])
		require.JSONEq(t, fmt.Sprintf(`{"formId":%q}`, form), string(entries[0].Payload))
	}

	t.Run("support_moderates", func(t *testing.T) {
		_, response := respond(t)
		moderated(t, "platform_support", remove(t, roleAuditUser(t, f, "support"), response))
	})
	t.Run("content_full_access_moderates", func(t *testing.T) {
		_, response := respond(t)
		moderated(t, "platform_content_full_access", remove(t, roleAuditUser(t, f, "content-full-access"), response))
	})
	t.Run("space_admin_moderates", func(t *testing.T) {
		_, response := respond(t)
		require.Empty(t, remove(t, f.admin, response))
	})
	t.Run("submitter_withdraws", func(t *testing.T) {
		author, response := respond(t)
		require.Empty(t, remove(t, author, response))
	})
	t.Run("platform_role_submitter_withdraws", func(t *testing.T) {
		author, response := respond(t, "support")
		require.Empty(t, remove(t, author, response))
	})
	t.Run("other_post_kind_unchanged", func(t *testing.T) {
		post, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Ordinary post", map[string]any{}, nil))
		require.Empty(t, codes)
		entries := remove(t, f.admin, post)
		require.Len(t, entries, 1)
		require.Equal(t, formResponseAuditEntry{Category: "entity_tombstoned", Action: "deletePost", Outcome: "committed",
			Role: "self", Payload: entries[0].Payload}, entries[0])
	})
}
