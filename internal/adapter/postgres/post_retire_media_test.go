package postgres

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A post whose comments hold an image must still retire.
func TestPostRetirementRemovesCommentMedia(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	var user, post, room, otherRoom uuid.UUID
	file, locator, inherited := uuid.New(), uuid.New(), uuid.New()
	otherFile, otherLocator := uuid.New(), uuid.New()
	hash := sha256.Sum256([]byte("comment image"))
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		name := "retire-" + uuid.NewString()
		if err := tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Retire','Writer','Retire Writer')->>'user_id')::uuid`,
			name, name+"@test.invalid").Scan(&user); err != nil {
			return err
		}
		var space uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Retire space',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, name, user).Scan(&space); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'With image comment',p_created_by=>$2),'text') RETURNING id`, space, user).Scan(&post); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'With image comment',p_created_by=>$2),'comments') RETURNING id`, post, user).Scan(&room); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Retained updates',p_created_by=>$2),'updates') RETURNING id`, space, user).Scan(&otherRoom); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,'retire-fixture',13,true)`, hash[:]); err != nil {
			return err
		}
		for _, use := range []struct{ file, locator, room uuid.UUID }{{file, locator, room}, {otherFile, otherLocator, otherRoom}} {
			if _, err := tx.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,owner_entity_id,attachment_state)
 VALUES($1,entity_bucket($2),$3,'image/png',13,'comment.png','{"format":"png","format_version":1}',$4,$2,'attached')`,
				use.file, use.room, hash[:], user); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO link(id,owner_entity_id,role,file_id,uri,created_by)
 VALUES($1,$2,public.link_protocol_role('mxc'),$3,$4,$5)`, use.locator, use.room, use.file, "mxc://platform.test/"+use.locator.String(), user); err != nil {
				return err
			}
		}
		// A post in a legacy inherited bucket owns a file in its space's bucket, opened in Collabora; retirement deletes
		// that row and its WOPI token too.
		if _, err := tx.Exec(ctx, `WITH own AS (DELETE FROM storage_bucket WHERE entity_id=$1), inherited AS (
INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,owner_entity_id,attachment_state)
 VALUES($2,$3,$4,'image/png',13,'inline.png','{"format":"png","format_version":1}',$5,$1,'attached') RETURNING id)
INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
SELECT gen_random_uuid()::text,id,$5,'read',now()+interval '1 hour' FROM inherited`,
			post, inherited, space, hash[:], user); err != nil {
			return err
		}
		for _, use := range []struct{ file, locator, room uuid.UUID }{{file, locator, room}, {otherFile, otherLocator, otherRoom}} {
			if _, err := tx.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,media_file_id,media_locator_id)
 SELECT $1,1,id,$2,jsonb_build_object('body','','file_id',$3::uuid,'locator_id',$4::uuid,
 'media_type','image','refs','{"actors":[],"subjects":[]}'::jsonb),$3,$4
 FROM attribute_type WHERE namespace='native' AND name='media' AND kind='message'`, use.room, user, use.file, use.locator); err != nil {
				return err
			}
		}
		return nil
	}))
	padPostProfiles(t, pool)
	// Give the media index the distribution of a deployed database. The unrelated synthetic scopes never enter the retirement.
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `WITH scopes AS MATERIALIZED (
 SELECT i,uuidv7() AS id FROM generate_series(0,15) i
)
INSERT INTO message(scope_id,origin_server_ts,kind_id,payload,media_file_id,media_locator_id)
SELECT s.id,g.id,k.id,'{}',CASE WHEN g.id<=43 THEN $1::uuid END,CASE WHEN g.id<=43 THEN $2::uuid END
FROM generate_series(1,8331) g(id) JOIN scopes s ON s.i=g.id%16
CROSS JOIN attribute_type k WHERE k.namespace='native' AND k.name='media' AND k.kind='message'`, otherFile, otherLocator)
		return err
	}))
	_, err := pool.Exec(ctx, `ANALYZE message`)
	require.NoError(t, err)

	actor := app.WithActor(ctx, app.ActorContext{Requester: user, Effective: user})
	require.NoError(t, store.WithTx(actor, func(ctx context.Context, tx app.Transaction) error {
		nodes, err := tx.Posts().RetirementTree(ctx, post)
		if err != nil {
			return err
		}
		return tx.Posts().Tombstone(ctx, nodes)
	}))
	var fileLeft, linkLeft, otherFileLeft, otherLinkLeft, blobLeft, targetProfile, otherMessage, otherProfile bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=ANY(ARRAY[$1,$8]::uuid[])) OR EXISTS(SELECT FROM access_tokens WHERE file_id=$8),
 EXISTS(SELECT FROM link WHERE id=$2),
 EXISTS(SELECT FROM file WHERE id=$3 AND owner_entity_id=$4), EXISTS(SELECT FROM link WHERE id=$5 AND file_id=$3),
 EXISTS(SELECT FROM blob WHERE content_hash=$6),
 EXISTS(SELECT FROM profile WHERE entity_id=$7),
 EXISTS(SELECT FROM message WHERE scope_id=$4 AND media_locator_id=$5 AND media_file_id=$3),
 EXISTS(SELECT FROM profile WHERE entity_id=$4)`, file, locator, otherFile, otherRoom, otherLocator, hash[:], room, inherited).
		Scan(&fileLeft, &linkLeft, &otherFileLeft, &otherLinkLeft, &blobLeft, &targetProfile, &otherMessage, &otherProfile))
	require.False(t, fileLeft, "the comment image's and the inherited bucket's file rows go with the post, with its token")
	require.False(t, linkLeft, "its mxc locator goes with it")
	require.True(t, otherFileLeft, "the other room still owns its own file use")
	require.True(t, otherLinkLeft, "the other room still has its locator")
	require.True(t, blobLeft, "both uses shared the same blob")
	require.False(t, targetProfile, "the retired room loses its profile")
	require.True(t, otherMessage, "the other room's attachment stays on its message")
	require.True(t, otherProfile, "the other room keeps its profile")
}

// The fixture has the same number of unrelated profile keys as a deployed database. Without statistics
// a single-page profile can make either the bound delete or the bound rename look like a scan.
func padPostProfiles(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `WITH padding AS (
 INSERT INTO entity(id,entity_type,parent_id,handle,created_by)
 SELECT uuidv7(),'post',platform_id(),'profile-padding-'||g,platform_id() FROM generate_series(1,54734) g
 RETURNING id
)
INSERT INTO profile(entity_id,entity_type,display_name,description)
SELECT id,'post','Unrelated profile',repeat('x',96) FROM padding`)
		return err
	}))
	_, err := pool.Exec(ctx, `ANALYZE entity,profile`)
	require.NoError(t, err)
}
