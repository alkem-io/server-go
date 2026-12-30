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

// The list round statements this change rewrote run here once each against a space of three members, three open requests
// and three files, so the package-wide plan guard audits their actual and their forced generic plans: the HTTP list tests
// that reach them run in another package, where the guard does not. Not run: NotificationRecipientDecisions (the
// notification preview round) and StorageScope (the Storage tab's gate), whose scans of every audience actor and of the
// scope's subtree are unchanged from develop and were never audited before. The library, template, calendar, task and
// inbox rounds run on empty tables.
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
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) SELECT sha256(n::text::bytea),'audit-'||n,1,true FROM generate_series(1,3) n`)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT uuidv7(),$1,sha256(n::text::bytea),'application/pdf',1,'audit-'||n||'.pdf','{"format":"application/pdf","format_version":1}',$2,'attached'
 FROM generate_series(1,3) n`, space, member)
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
		"StorageFilesRound": func() error {
			return store.WithReadTransactionOptions(ctx, pgx.TxOptions{}, func(ctx context.Context, b *BoundStore) error {
				rows, err := b.q.StorageFilesRound(ctx, sqlc.StorageFilesRoundParams{Buckets: []uuid.UUID{space}, Span: 501})
				require.Len(t, rows, 3)
				return err
			})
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
			_, _, err := store.DirectScan(app.MembershipListInput{Resource: space, Role: &role})(ctx, 501)
			return err
		},
	} {
		require.NoError(t, read(), name)
	}
}
