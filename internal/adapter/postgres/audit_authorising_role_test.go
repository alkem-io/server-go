package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAuditAuthorisingRoleNamesTheHeldOwningPlatformRole(t *testing.T) {
	t.Parallel()
	store, other, pool, ctx := auditAdmissionFixture(t)
	operators := []string{"support", "users-admin"}
	for _, tc := range []struct {
		name    string
		held    []string
		expired bool
		subject string // "other", "self" or "nil"
		owners  []string
		want    audit.InitiatorRole
	}{
		{"support", []string{"support"}, false, "other", operators, "platform_support"},
		{"users_admin", []string{"users-admin"}, false, "other", operators, "platform_users_admin"},
		{"two_owners", []string{"users-admin", "support"}, false, "other", operators, "platform_support"},
		{"two_owners_reverse_order", []string{"users-admin", "support"}, false, "other", []string{"users-admin", "support"}, "platform_users_admin"},
		{"hyphen_spelling", []string{"roles-admin"}, false, "other", []string{"roles-admin", "users-admin"}, "platform_roles_admin"},
		{"not_an_owner", []string{"audit-reader"}, false, "other", operators, ""},
		{"plain_user", nil, false, "other", operators, ""},
		{"expired", []string{"support"}, true, "other", operators, ""},
		{"self", []string{"support"}, false, "self", operators, ""},
		{"nil_subject", []string{"support"}, false, "nil", operators, "platform_support"},
		{"no_owners", []string{"support"}, false, "other", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actor := &user.User{Email: tc.name + "@authorising-role.test"}
			_, err := testkit.SeedUserGraph(ctx, pool, actor, "Actor "+tc.name)
			require.NoError(t, err)
			for _, role := range tc.held {
				expiry := "now()+interval '1 day'"
				if tc.expired {
					expiry = "now()-interval '1 hour'"
				}
				_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,created_at,expires_at)
 VALUES($1,platform_id(),$2,now()-interval '1 day',`+expiry+`)`, actor.ID, role)
				require.NoError(t, err)
			}
			subject := map[string]*uuid.UUID{"other": &other, "self": &actor.ID, "nil": nil}[tc.subject]
			var got audit.InitiatorRole
			callCtx := app.WithActor(ctx, app.ActorContext{Requester: actor.ID, Effective: actor.ID})
			require.NoError(t, store.WithTx(callCtx, func(ctx context.Context, port app.Transaction) error {
				got, err = port.(*transaction).Audit().AuthorisingRole(ctx, subject, tc.owners...)
				return err
			}))
			require.Equal(t, tc.want, got)
			if tc.subject == "self" { // the caller asks no role for an action on oneself
				return
			}
			// the same answer, written by the statement that appends the entry
			entry := &audit.Write{Category: "platform_role_assignment", Action: "set_service_profile", SubjectID: subject,
				Outcome: audit.OutcomeCommitted, Payload: json.RawMessage(`{}`), RoleOwners: tc.owners}
			require.NoError(t, store.WithTx(callCtx, func(ctx context.Context, port app.Transaction) error {
				return port.(*transaction).Audit().Append(ctx, entry)
			}))
			var recorded string
			require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(initiator_role,'') FROM audit_entry WHERE id=$1`, entry.ID).Scan(&recorded))
			require.Equal(t, string(tc.want), recorded)
		})
	}
}

func TestAuditCreditsTheGivenInitiatorAndFindsTheFirstCorrelatedEntry(t *testing.T) {
	t.Parallel()
	store, subject, pool, ctx := auditAdmissionFixture(t)
	bound := &user.User{Email: "bound@credit.test"}
	_, err := testkit.SeedUserGraph(ctx, pool, bound, "Bound actor")
	require.NoError(t, err)
	offerer := &user.User{Email: "offerer@credit.test"}
	_, err = testkit.SeedUserGraph(ctx, pool, offerer, "Offerer")
	require.NoError(t, err)
	callCtx := app.WithActor(ctx, app.ActorContext{Requester: bound.ID, Effective: bound.ID})
	category := audit.Category("organization_administration")
	correlation := uuid.New()
	appendEntry := func(initiator *uuid.UUID) *audit.Write {
		entry := &audit.Write{Category: category, Action: "accept_membership_invitation", SubjectID: &subject,
			InitiatorRole: "platform_support", Initiator: initiator, Outcome: audit.OutcomeCommitted, CorrelationID: &correlation}
		require.NoError(t, store.Audit().Append(callCtx, entry))
		return entry
	}
	credited, plain := appendEntry(&offerer.ID), appendEntry(nil)
	for _, want := range []struct{ id, initiator uuid.UUID }{{credited.ID, offerer.ID}, {plain.ID, bound.ID}} {
		var initiatorID, effectiveID uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT initiator_id,effective_actor_id FROM audit_entry WHERE id=$1`, want.id).Scan(&initiatorID, &effectiveID))
		require.Equal(t, want.initiator, initiatorID)
		require.Equal(t, bound.ID, effectiveID)
	}

	found, err := store.Audit().FindCorrelated(callCtx, subject, category, correlation)
	require.NoError(t, err)
	require.Equal(t, credited.ID, found.ID)
	require.Equal(t, &offerer.ID, found.InitiatorID)
	require.Equal(t, audit.InitiatorRole("platform_support"), found.InitiatorRole)
	_, err = store.Audit().FindCorrelated(callCtx, subject, category, uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = store.Audit().FindCorrelated(callCtx, bound.ID, category, correlation)
	require.ErrorIs(t, err, domain.ErrNotFound)
}
