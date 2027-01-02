package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The list round statements this change rewrote run here once each, through the store methods that run them, against a
// space with a subspace, three members, three open requests and six files, so the package-wide plan guard audits their
// actual and their forced generic plans: the HTTP list tests that reach them run in another package, where the guard
// does not. DirectCandidates runs through its sqlc statement, not DirectScan: the store method also reads
// RoleGrantPrivileges, a develop statement this change does not touch, which the guard flags on its own. Not run: NotificationRecipientDecisions (the notification preview round). Each of its three candidate streams
// (the named recipients, probed in id order; the holders of each role on each resource, one actor kind at a time through
// credential_holders_typed; an audience's actors, one kind at a time through idx_entity_type_id) reads from the cursor
// and stops after the span's eligible ids, and its verdicts are one hashed set. The guard still rejects three lines of
// it: authz_native_check once for each candidate (as develop had), the selectors scanned once for each actor kind and one
// scan of the entity_type_config catalogue. The library, template, calendar, task and inbox rounds run on empty tables.
func TestListRoundStatementsRunUnderThePlanAudit(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	room, member, _ := modelRoom(t, pool)
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, room).Scan(&space))
	_, err := pool.Exec(t.Context(), `SELECT count(create_membership_request(uuidv7(),$1,'membership_invitation',
 (create_user_graph(NULL,'audit-'||n||'@fixture.invalid','Audit','Candidate','Audit candidate '||n)->>'user_id')::uuid,
 NULL,ARRAY['member']::authz_credential_role[],'m',NULL,NULL,$2,now(),NULL,false)) FROM generate_series(1,3) n`, space, member)
	require.NoError(t, err)
	var subspace uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SELECT set_write_actor($1)`, member)
		require.NoError(t, err)
		return tx.QueryRow(t.Context(), `SELECT create_space_graph($1,'audit-'||left(gen_random_uuid()::text,8),'Audit subspace',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":true,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_created_by=>$2)`, space, member).Scan(&subspace)
	}))
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) SELECT sha256(n::text::bytea),'audit-'||n,1,true FROM generate_series(1,6) n`)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT uuidv7(),CASE WHEN n<4 THEN $1::uuid ELSE $3::uuid END,sha256(n::text::bytea),'application/pdf',1,'audit-'||n||'.pdf','{"format":"application/pdf","format_version":1}',$2::uuid,'attached'
 FROM generate_series(1,6) n`, space, member, subspace)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: member, Effective: member})
	role, page := "member", int32(500)
	for name, read := range map[string]func() error{
		"GetMembershipActors": func() error {
			_, err := store.MembershipMembers(ctx, app.MembershipListInput{Resource: space, First: 500})
			return err
		},
		"MembershipRequestsPage": func() error {
			_, _, _, _, err := store.MembershipRequestsPage(ctx, app.RequestPageInput{Resource: &space, First: 500})
			return err
		},
		"RoomMentionCandidates": func() error {
			_, _, _, err := store.RoomMentionCandidates(ctx, room, "", nil, 500)
			return err
		},
		"StorageScope and StorageFilesRound": func() error {
			files, err := store.StorageFiles(ctx, app.StorageQuery{Resource: space, IncludeSubspaces: true, Total: true, Limit: 500})
			require.Len(t, files.Rows, 6)
			return err
		},
		"ReadLibraryCatalogue": func() error {
			_, _, _, err := store.ReadLibraryCatalogue(ctx, app.LibraryCatalogueQuery{EntityType: "innovation_pack", Page: page})
			return err
		},
		"ReadTemplates": func() error {
			_, err := store.ReadTemplates(ctx, app.TemplateQuery{Scope: &space, Page: &page})
			return err
		},
		"NotificationInbox": func() error {
			_, _, err := store.Notifications().NotificationPage(ctx, member, 500, app.NotificationInboxQuery{})
			return err
		},
		"ReadSpaceEventWindow": func() error {
			_, err := store.ReadSpaceEventWindow(ctx, app.SpaceEventWindow{Space: space}, nil, nil, 500)
			return err
		},
		"ReadMyTasks": func() error {
			_, err := store.ReadMyTasks(ctx, nil, nil, 500)
			return err
		},
		"DirectCandidates": func() error {
			return store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
				_, err := bound.q.DirectCandidates(ctx, sqlc.DirectCandidatesParams{Resource: space, Role: role,
					Allowed: []string{"GRANT"}, ActorKinds: store.registry.actorKindList(), PageLimit: 501})
				return err
			})
		},
	} {
		require.NoError(t, read(), name)
	}
}
