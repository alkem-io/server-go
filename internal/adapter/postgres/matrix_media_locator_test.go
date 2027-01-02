package postgres

import (
	"context"
	"crypto/sha256"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixMediaSelectsTheExactRoomLocator(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	uploader, viewer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	createRoom := func(peer uuid.UUID) uuid.UUID {
		t.Helper()
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, uploader), app.CreateConversationInput{
			Direct: true, Invitees: []uuid.UUID{peer},
		})
		require.NoError(t, err)
		return room
	}
	roomA, roomB := createRoom(outsider), createRoom(viewer)

	viewerCtx := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})
	hash := sha256.Sum256([]byte("imported image"))
	_, err := pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,'matrix-fixture',14,true)`, hash[:])
	require.NoError(t, err)
	plant := func(owner, file, locator uuid.UUID, role, uri string) uuid.UUID {
		t.Helper()
		var event uuid.UUID
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,entity_bucket($2),$3,'image/png',14,'attachment.png','{"format":"png","format_version":1}',$4,'attached')
 ON CONFLICT (id) DO NOTHING`,
				file, owner, hash[:], uploader); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, owner, file); err != nil {
				return err
			}
			if role == "mxc_avatar" {
				if _, err := tx.Exec(ctx, `UPDATE profile SET avatar_file_id=$2 WHERE entity_id=$1`, owner, file); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO link(id,owner_entity_id,role,file_id,uri,created_by)
 VALUES($1,$2,public.link_protocol_role($3),$4,$5,$6)`, locator, owner, role, file, uri, uploader); err != nil {
				return err
			}
			if role == "mxc_avatar" {
				return nil
			}
			return tx.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,media_file_id,media_locator_id)
 SELECT $1,COALESCE((SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=$1),1),id,$2,
 jsonb_build_object('body','attachment.png','file_id',$3::uuid,'locator_id',$4::uuid,
 'media_type','image','refs','{"actors":[],"subjects":[]}'::jsonb),$3,$4
 FROM attribute_type WHERE namespace='native' AND name='media' AND kind='message' RETURNING id`, owner, uploader, file, locator).Scan(&event)
		}))
		return event
	}

	const legacyURI = "mxc://legacy.test/imported-media"
	fileA, fileB := uuid.New(), uuid.New()
	locatorA, otherLocatorA, locatorB := uuid.New(), uuid.New(), uuid.New()
	eventA := plant(roomA, fileA, locatorA, "mxc", "mxc://platform.test/"+locatorA.String())
	plant(roomA, fileA, otherLocatorA, "mxc", "mxc://platform.test/"+otherLocatorA.String())
	plant(roomB, fileB, locatorB, "mxc", legacyURI)
	wantA := fileverdict.MatrixRead{FileID: fileA, CanRead: true}
	wantB := fileverdict.MatrixRead{FileID: fileB, CanRead: true}
	found, err := store.ReadMatrixMedia(viewerCtx, locatorB)
	require.NoError(t, err)
	require.Equal(t, wantB, found, "the canonical locator ID resolves the stored legacy URI")
	found, err = store.ReadMatrixMedia(viewerCtx, locatorA)
	require.NoError(t, err)
	require.Empty(t, found, "READ on room B does not widen room A's locator")
	outsiderCtx := app.WithActor(ctx, app.ActorContext{Requester: outsider, Effective: outsider})
	found, err = store.ReadMatrixMedia(outsiderCtx, locatorA)
	require.NoError(t, err)
	require.Equal(t, wantA, found, "a reader of room A can read its copy of the shared blob")
	found, err = store.ReadMatrixMedia(viewerCtx, uuid.New())
	require.NoError(t, err)
	require.Empty(t, found, "an unknown locator reveals no file")

	avatar, avatarFile := uuid.New(), uuid.New()
	avatarURI := "mxc://platform.test/" + avatar.String()
	plant(uploader, avatarFile, avatar, "mxc_avatar", avatarURI)
	wantAvatar := fileverdict.MatrixRead{FileID: avatarFile, CanRead: true}
	found, err = store.ReadMatrixMedia(viewerCtx, avatar)
	require.NoError(t, err)
	require.Equal(t, wantAvatar, found, "exact avatar locators still use the actor face")
	set, calls := map[uuid.UUID]fileverdict.MatrixRead{}, []int64{}
	require.NoError(t, store.WithReadTransaction(viewerCtx, func(ctx context.Context, bound *BoundStore) error {
		count := func(query string, args ...any) error {
			rows, err := bound.db.Query(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var locator uuid.UUID
				var read fileverdict.MatrixRead
				if err := rows.Scan(&locator, &read.FileID, &read.CanRead); err != nil {
					return err
				}
				require.NotContains(t, set, locator, "one row per locator")
				set[locator] = read
			}
			if err := rows.Err(); err != nil {
				return err
			}
			var n int64
			err = bound.db.QueryRow(ctx, `SELECT COALESCE(sum(calls),0) FROM pg_stat_xact_user_functions WHERE funcname='authz_evaluate'`).Scan(&n)
			calls = append(calls, n)
			return err
		}
		if _, err := bound.db.Exec(ctx, `SET LOCAL track_functions = 'all'`); err != nil {
			return err
		}
		const media = `SELECT locator,file_id,can_read FROM public.matrix_media_access(bound_actor(),$1)`
		if err := count(media, []uuid.UUID{locatorB, locatorA, avatar, uuid.New()}); err != nil {
			return err
		}
		return count(media, []uuid.UUID{})
	}))
	require.Equal(t, map[uuid.UUID]fileverdict.MatrixRead{locatorB: wantB, avatar: wantAvatar, locatorA: {FileID: fileA}}, set,
		"one call answers each locator as it answers alone, and an unknown locator returns no row")
	require.Equal(t, []int64{1, 2}, calls, "a mixed set and an empty set each take exactly one evaluation")
	unadmitted := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: outsider})
	require.ErrorContains(t, store.WithReadTransaction(unadmitted, func(ctx context.Context, bound *BoundStore) error {
		_, err := bound.db.Exec(ctx, `SELECT bound_actor()`)
		require.NoError(t, err, "the pair binds; the media read refuses it")
		_, err = bound.db.Exec(ctx, `SELECT FROM public.matrix_media_access(bound_actor(),'{}'::uuid[])`)
		return err
	}), "bound acting identity is not admitted", "an empty set still admits the acting pair")

	envelopes := matrixclient.Envelopes{IDs: matrixclient.MatrixIDs{Server: "platform.test"}}
	writer := app.NativeMessageService{Repository: store.NativeMessageWriter(envelopes)}
	_, err = writer.Redact(conversationCreateActor(ctx, uploader), app.RedactMessageInput{RoomID: roomA, MessageID: eventA, TransactionID: "retire-first"})
	require.NoError(t, err)
	found, err = store.ReadMatrixMedia(outsiderCtx, locatorA)
	require.NoError(t, err)
	require.Empty(t, found, "redaction retires room A's locator")
	found, err = store.ReadMatrixMedia(outsiderCtx, otherLocatorA)
	require.NoError(t, err)
	require.Equal(t, wantA, found, "an imported second locator in the same room still serves its file")
	found, err = store.ReadMatrixMedia(viewerCtx, locatorB)
	require.NoError(t, err)
	require.Equal(t, wantB, found, "room B still serves its own copy of the shared blob")

	sharedLocator := uuid.New()
	shared := plant(roomA, fileA, sharedLocator, "mxc", "mxc://platform.test/"+sharedLocator.String())
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,media_file_id,media_locator_id)
 SELECT $1,(SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=$1),kind_id,sender_id,payload,media_file_id,media_locator_id
 FROM message WHERE id=$2`, roomB, shared)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE message SET media_file_id=NULL,media_locator_id=NULL WHERE id=$1`, shared)
	require.NoError(t, err)
	locators := make([]uuid.UUID, 10)
	locators[0] = sharedLocator
	for i := 1; i < len(locators); i++ {
		locators[i] = uuid.New()
	}
	_, err = pool.Exec(ctx, `INSERT INTO link(id,owner_entity_id,role,file_id,uri,created_by)
 SELECT id,$1,link_protocol_role('mxc'),$2,'mxc://platform.test/'||id,$3 FROM unnest($4::uuid[]) AS u(id)`,
		roomA, fileA, uploader, locators[1:])
	require.NoError(t, err)
	require.NoError(t, writeOnly(conversationCreateActor(ctx, uploader), store, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.RetireUnusedMatrixMedia(ctx, sqlc.RetireUnusedMatrixMediaParams{Room: roomA, Locators: locators})
	}))
	var kept []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT ARRAY(SELECT id FROM link WHERE id=ANY($1))`, locators).Scan(&kept))
	require.Equal(t, []uuid.UUID{sharedLocator}, kept, "a message in another room keeps its locator in the batch")
}

func TestMatrixMediaValidatesStagedFilesAndAssociatesConcurrentSends(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	uploader, peer, third := creationTestActors(t, pool)
	uploaderCtx := conversationCreateActor(ctx, uploader)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(uploaderCtx, app.CreateConversationInput{
		Direct: true, Invitees: []uuid.UUID{peer},
	})
	require.NoError(t, err)
	otherRoom, err := (&app.ConversationService{Rooms: store}).CreateConversation(uploaderCtx, app.CreateConversationInput{
		Direct: true, Invitees: []uuid.UUID{third},
	})
	require.NoError(t, err)
	ids := matrixclient.MatrixIDs{Server: "platform.test"}
	envelopes := matrixclient.Envelopes{IDs: ids}
	writer := app.NativeMessageService{Repository: store.NativeMessageWriter(envelopes)}
	var bucket uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket($1)`, uploader).Scan(&bucket))
	limits, err := store.MessageMediaLimits(uploaderCtx)
	require.NoError(t, err)
	stage := func(mime, format string, size int64) (uuid.UUID, uuid.UUID) {
		t.Helper()
		locator := uuid.New()
		file := locator
		hash := sha256.Sum256([]byte(locator.String()))
		_, err := pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true)`, hash[:], locator.String(), size)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 VALUES($1,$2,$3,$4,$5,'fixture',jsonb_build_object('format',$6::text,'format_version',1),$7)`,
			file, bucket, hash[:], mime, size, format, uploader)
		require.NoError(t, err)
		require.ErrorIs(t, store.CompleteMatrixUpload(uploaderCtx, app.UploadClaims{FileID: uuid.New(), Bucket: bucket}, file, ids.Media(locator)), domain.ErrNotFound)
		require.NoError(t, store.CompleteMatrixUpload(uploaderCtx, app.UploadClaims{FileID: locator, Bucket: bucket}, file, ids.Media(locator)))
		return locator, file
	}
	message := func(locator uuid.UUID, mediaType, transaction string) app.SendMessageInput {
		return app.SendMessageInput{RoomID: room, Body: "fixture", TransactionID: transaction,
			Attachment: &app.SendMessageAttachment{LocatorID: locator, ContentURI: ids.Media, MediaType: mediaType}}
	}

	t.Run("type mismatch", func(t *testing.T) {
		locator, file := stage("image/png", "png", 14)
		_, err := writer.Send(uploaderCtx, message(locator, "video", "type mismatch"))
		require.ErrorIs(t, err, domain.ErrInvalid)
		var owner, linkedFile uuid.UUID
		var messages int
		require.NoError(t, pool.QueryRow(ctx, `SELECT owner_entity_id,file_id,
 (SELECT count(*) FROM message WHERE media_locator_id=$1) FROM link WHERE id=$1`, locator).Scan(&owner, &linkedFile, &messages))
		require.Equal(t, uploader, owner)
		require.Equal(t, file, linkedFile)
		require.Zero(t, messages)
	})

	t.Run("comment room takes images only", func(t *testing.T) {
		// The legacy image list (room.attachment.send.ts:18–23,47) applies to the shared comments kind.
		var comments uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `WITH space AS (SELECT create_space_graph(platform_id(), 'comment-image-fixture', 'Comment images',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'), $1) AS id),
 callout AS (INSERT INTO post(id,content_kind,response_kind)
 SELECT create_entity_with_profile('post',space.id,NULL,'Comment image callout',p_created_by=>$1),'text','text' FROM space RETURNING id)
 INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',callout.id,NULL,'Comment image room',p_created_by=>$1),'comments'
 FROM callout RETURNING id`, uploader).Scan(&comments))
		send := func(mime, format, mediaType string) error {
			locator, _ := stage(mime, format, 14)
			_, err := writer.Send(uploaderCtx, app.SendMessageInput{RoomID: comments, Body: "fixture", TransactionID: mime,
				Attachment: &app.SendMessageAttachment{LocatorID: locator, ContentURI: ids.Media, MediaType: mediaType}})
			return err
		}
		require.ErrorIs(t, send("application/pdf", "pdf", "file"), domain.ErrInvalid)
		require.ErrorIs(t, send("image/svg+xml", "svg", "image"), domain.ErrInvalid)
		require.NoError(t, send("image/png", "png", "image"))
	})

	expired, expiredFile := stage("image/png", "png", 14)
	_, err = pool.Exec(ctx, `UPDATE file SET created_at=now()-interval '7 days',touched_at=now()-interval '7 days' WHERE id=$1`, expiredFile)
	require.NoError(t, err)
	stale := message(expired, "image", "expired-upload")
	stale.RoomID = otherRoom
	_, err = writer.Send(uploaderCtx, stale)
	require.NoError(t, err, "its creator reads a staged upload past the grace, so their own send attaches it")

	locator, stagedFile := stage("image/png", "png", 14)
	barrier := &matrixMediaAssociationBarrier{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = barrier
	concurrentPool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(concurrentPool.Close)
	concurrent := app.NativeMessageService{Repository: registeredStore(t, pgscope.New(concurrentPool)).NativeMessageWriter(envelopes)}
	sendTogether := func(statement, firstID, secondID string, sequential bool) (app.MessageWriteResult, app.MessageWriteResult) {
		t.Helper()
		barrier.statement = statement
		barrier.ready = make(chan chan struct{}, 2)
		barrier.attempts.Store(0)
		raceCtx, cancel := context.WithTimeout(uploaderCtx, 10*time.Second)
		defer cancel()
		type result struct {
			write app.MessageWriteResult
			err   error
		}
		results := make(chan result, 2)
		var release [2]chan struct{}
		for i, transaction := range []string{firstID, secondID} {
			go func() {
				write, err := concurrent.Send(raceCtx, message(locator, "image", transaction))
				results <- result{write: write, err: err}
			}()
			select {
			case release[i] = <-barrier.ready:
			case <-raceCtx.Done():
				t.Fatalf("both sends must reach %s", statement)
			}
			if i == 0 && statement == "InsertNativeMessage" {
				// Keep timestamp conflicts from masking the duplicate transaction insert.
				time.Sleep(2 * time.Millisecond)
			}
		}
		close(release[0])
		var first result
		if sequential {
			first = <-results
		}
		close(release[1])
		if !sequential {
			first = <-results
		}
		second := <-results
		require.NoError(t, first.err)
		require.NoError(t, second.err)
		return first.write, second.write
	}
	first, second := sendTogether("AssociateMatrixMedia", "first-attachment", "second-attachment", false)

	require.NotNil(t, first.RecordID)
	require.NotNil(t, second.RecordID)
	require.NotEqual(t, *first.RecordID, *second.RecordID)
	var assertions struct {
		owner, file                    uuid.UUID
		occurrences, ownerRefs, copies int
	}
	require.NoError(t, pool.QueryRow(ctx, `SELECT l.owner_entity_id,l.file_id,
 (SELECT count(*) FROM message WHERE scope_id=$2 AND media_locator_id=l.id AND media_file_id=l.file_id),
 (SELECT count(*) FROM file WHERE owner_entity_id=$2 AND id=l.file_id),
 (SELECT count(*) FROM file WHERE id<>staged.id AND content_hash=staged.content_hash)
 FROM link l JOIN file staged ON staged.id=$3 WHERE l.id=$1`, locator, room, stagedFile).
		Scan(&assertions.owner, &assertions.file, &assertions.occurrences, &assertions.ownerRefs, &assertions.copies))
	require.Equal(t, room, assertions.owner)
	require.NotEqual(t, stagedFile, assertions.file)
	require.Equal(t, 1, assertions.occurrences)
	require.Equal(t, 1, assertions.ownerRefs)
	require.Equal(t, 2, assertions.copies, "each send owns a copy and the association loser leaves no extra file")
	missingFormatter := message(locator, "image", "missing-formatter")
	missingFormatter.Attachment.ContentURI = nil
	_, err = writer.Send(uploaderCtx, missingFormatter)
	require.ErrorIs(t, err, domain.ErrInvalid)

	first, second = sendTogether("InsertNativeMessage", "same-transaction", "same-transaction", false)
	require.NotNil(t, first.RecordID)
	require.Equal(t, first.RecordID, second.RecordID)
	var files, events, locators int
	require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM file WHERE bucket_id=$1),
 (SELECT count(*) FROM message WHERE scope_id=$1), (SELECT count(*) FROM link WHERE owner_entity_id=$1)`, room).Scan(&files, &events, &locators))
	require.Equal(t, 3, events)
	require.Equal(t, events, files, "the concurrent retry leaves no extra file")
	require.Equal(t, events, locators, "the concurrent retry leaves no extra locator")

	_, err = pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=56 WHERE entity_id=$1`, room)
	require.NoError(t, err)
	first, second = sendTogether("CopyFiles", "quota-transaction", "quota-transaction", true)
	require.NotNil(t, first.RecordID)
	require.Equal(t, first.RecordID, second.RecordID, "the winner can fill the quota before the concurrent retry copies")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE bucket_id=$1`, room).Scan(&files))
	require.Equal(t, 4, files)

	_, err = pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, room)
	require.NoError(t, err)
	outsideUploadPolicy, original := stage("image/svg+xml", "svg", limits.MaxSize+1)
	written, err := writer.Send(uploaderCtx, message(outsideUploadPolicy, "file", "outside-upload-policy"))
	require.NoError(t, err)
	require.NotNil(t, written.RecordID)
	var copied uuid.UUID
	var sameBlob bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT f.id,f.content_hash=source.content_hash FROM message m
 JOIN file f ON f.id=m.media_file_id JOIN file source ON source.id=$2 WHERE m.id=$1`, written.RecordID, original).Scan(&copied, &sameBlob))
	require.NotEqual(t, original, copied)
	require.True(t, sameBlob)
}

type matrixMediaAssociationBarrier struct {
	statement string
	attempts  atomic.Int32
	ready     chan chan struct{}
}

func (b *matrixMediaAssociationBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if pgscope.StatementName(data.SQL) == b.statement && b.attempts.Add(1) <= 2 {
		release := make(chan struct{})
		b.ready <- release
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*matrixMediaAssociationBarrier) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}
