package graphql_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// A stored organisation admin notice is kept only while its recipient holds GRANT on the organisation (#24). Demotion,
// leaving, deleting the account and deleting the organisation delete it in the same change; a demoted admin who is
// still an owner keeps it, and getting the admin role back restores nothing.
func TestOrganizationAdminNoticesDeletedWithTheRole(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	read := &app.SubtreeService{Repository: f.store, Faces: f.store, Accounts: f.store}
	boot := &app.BootService{Reader: read, Repository: f.store, Domain: "platform.test"}
	guard := &app.AuthzGuard{Access: f.store.Credentials(), Logger: zap.NewNop()}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: &app.Services{
		Boot: boot, Subtree: read, Guard: guard, Viewer: &app.ViewerService{Reader: f.store, Subtree: read, Accounts: f.store},
		Membership:      &app.MembershipService{Repository: f.store, Boot: boot, Repo: f.store, Guard: guard, Reader: f.store},
		MembershipRoles: &app.MembershipRoleService{Tx: f.store, Reader: f.store},
		ActorLifecycle:  &app.ActorLifecycle{Repository: f.store},
		Notifications:   &app.NotificationService{Repo: f.store.Notifications()},
	}}, Directives: resolver.Directives()}), true, false, f.store.WithQueryRead)
	org := inviteOrganization(t, f.pool, uuid.Nil, "Notice deletion organization")
	admin := func(name string, roles ...string) uuid.UUID {
		actor, _ := inviteUser(t, f.pool, name)
		f.grant(t, actor, org, append([]string{"associate", "admin"}, roles...)...)
		return actor
	}
	demoted, owner, leaver, deleted := admin("Demoted admin"), admin("Owning admin", "owner"), admin("Leaving admin"), admin("Deleted admin")
	f.grant(t, f.admin, entity.PlatformID, "users-admin")
	ctx, pump := issuedNoticePump(t, f, requestNoticeFact)
	applicant, _ := inviteUser(t, f.pool, "Notice applicant")
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	require.Empty(t, f.do(t, applicant, apply, map[string]any{"actor": applicant, "target": org}).Errors)
	pump(requestNoticeFact, org, 0)
	stored := func(recipient uuid.UUID) int {
		t.Helper()
		var count int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification n JOIN attribute_type t ON t.id=n.type_id
			WHERE n.recipient_id=$1 AND t.name='organization_associate_application'`, recipient).Scan(&count))
		return count
	}
	seen := func(recipient uuid.UUID) int {
		t.Helper()
		answer := f.do(t, recipient, `{notifications(categories:[ORGANIZATION]){edges{node{type}}}}`, nil)
		require.Empty(t, answer.Errors)
		return strings.Count(string(answer.Data), `"type":"organization_associate_application"`)
	}
	for _, recipient := range []uuid.UUID{demoted, owner, leaver, deleted} {
		require.Equal(t, []int{1, 1}, []int{stored(recipient), seen(recipient)})
	}
	const setRoles = `mutation($resource:UUID!,$actor:UUID!,$roles:[String!]!){setRoles(resource:$resource,actor:$actor,roles:$roles){viewer{id}}}`
	roles := func(caller, target uuid.UUID, roles ...string) {
		t.Helper()
		require.Empty(t, f.do(t, caller, setRoles, map[string]any{"resource": org, "actor": target, "roles": roles}).Errors)
	}

	roles(leaver, demoted, "associate")
	require.Zero(t, stored(demoted), "a demoted admin's notice is deleted")
	roles(leaver, demoted, "associate", "admin")
	require.Equal(t, []int{0, 0}, []int{stored(demoted), seen(demoted)}, "getting the admin role back restores nothing")
	roles(leaver, owner, "associate", "owner")
	require.Equal(t, []int{1, 1}, []int{stored(owner), seen(owner)}, "an owner still holds GRANT on the organisation")

	require.Empty(t, f.do(t, leaver, `mutation($resource:UUID!){leave(resource:$resource){viewer{id}}}`, map[string]any{"resource": org}).Errors)
	require.Zero(t, stored(leaver), "leaving deletes the notice")

	const park = `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id mode}}`
	require.Empty(t, f.do(t, f.admin, park, map[string]any{"id": deleted}).Errors)
	require.Zero(t, stored(deleted), "deleting the account deletes the notice")
	const scrub = `mutation($id:UUID!){parkActor(id:$id,mode:SCRUB){id mode}}` // how an owner deletes its organisation
	require.Empty(t, f.do(t, owner, scrub, map[string]any{"id": org}).Errors)
	require.Zero(t, stored(owner), "deleting the organisation deletes its notices")
}
