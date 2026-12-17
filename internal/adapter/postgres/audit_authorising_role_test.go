package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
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
		})
	}
}
