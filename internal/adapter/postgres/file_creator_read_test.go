package postgres

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestFileCreatorReadsTheirOwnLiveFile is the witness through authz_file_access and
// matrix_media_access: the creator reads their file attached to a post in a space they left, their upload never attached
// after the staging grace, and their chat attachment after removal from the chat. A stranger reads none of them, and a
// deleted file is closed to its creator.
func TestFileCreatorReadsTheirOwnLiveFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	creator, member, stranger := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, creator),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{member}})
	require.NoError(t, err)
	posted, staged, chat, locator := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	hash := sha256.Sum256([]byte("creator file"))
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var space, post uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Creator','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "creator-"+uuid.NewString(), member).Scan(&space); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,'creator-post','Creator post',NULL,NULL,$2),'text') RETURNING id`, space, member).Scan(&post); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,'creator-file',12,true)`, hash[:])
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state,
 owner_entity_id,created_at,touched_at)
 SELECT x.id,entity_bucket(COALESCE(x.owner,$1)),$2,'image/png',12,'own.png','{"format":"png","format_version":1}',$1,x.state,x.owner,
  now()-interval '30 days',now()-interval '30 days'
 FROM (VALUES($3::uuid,$4::uuid,'attached'),($5,NULL,'never'),($6,$7,'attached')) x(id,owner,state)`,
				creator, hash[:], posted, post, staged, chat, room)
		}
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO link(id,owner_entity_id,role,file_id,uri,created_by)
 VALUES($1,$2,public.link_protocol_role('mxc'),$3,$4,$5)`, locator, room, chat, "mxc://platform.test/"+locator.String(), creator)
		}
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,media_file_id,media_locator_id)
 SELECT $1,1,id,$2,jsonb_build_object('body','own.png','file_id',$3::uuid,'locator_id',$4::uuid,'media_type','image',
  'refs','{"actors":[],"subjects":[]}'::jsonb),$3,$4
 FROM attribute_type WHERE namespace='native' AND name='media' AND kind='message'`, room, creator, chat, locator)
		}
		if err == nil { // both participants are removed from the chat
			_, err = tx.Exec(ctx, `DELETE FROM credential WHERE resource_id=$1`, room)
		}
		return err
	}))
	as := func(actor uuid.UUID) context.Context {
		return app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
	}
	reads := func(actor uuid.UUID) []bool {
		t.Helper()
		var result []bool
		for _, file := range []uuid.UUID{posted, staged, chat} {
			verdict, err := store.FileOccurrenceAccess(as(actor), actor, file, app.FileAccessRequest{})
			require.NoError(t, err)
			result = append(result, verdict.Readable)
		}
		media, err := store.ReadMatrixMedia(as(actor), locator)
		require.NoError(t, err)
		return append(result, media.CanRead)
	}
	require.Equal(t, []bool{true, true, true, true}, reads(creator), "post in a space left, grace passed, chat left")
	require.Equal(t, []bool{false, false, false, false}, reads(stranger))
	require.Equal(t, []bool{true, false, false, false}, reads(member), "the space admin reads the post; the chat is closed to all")
	_, err = pool.Exec(ctx, `DELETE FROM file WHERE id=$1`, staged)
	require.NoError(t, err)
	verdict, err := store.FileOccurrenceAccess(as(creator), creator, staged, app.FileAccessRequest{})
	require.NoError(t, err)
	require.False(t, verdict.Readable, "a deleted file is closed to its creator")
}
