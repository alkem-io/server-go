package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixCreateRoomAdoptsOnlyItsCreatorsStagedImage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	creator, peer, outsider := creationTestActors(t, pool)
	ids := matrixclient.MatrixIDs{Server: "avatar.test"}
	handler := &matrixclient.CreateRoomHandler{Conversations: &app.ConversationService{Rooms: store},
		IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 4096}
	router := chi.NewRouter()
	matrixclient.Mount(router, matrixclient.RouteGroup{
		Authenticate: func(next http.Handler) http.Handler { return next },
		Routes:       handler.Routes,
	})
	roomRequest := func(actor, partner, locator uuid.UUID, name string, direct bool) *httptest.ResponseRecorder {
		t.Helper()
		const device = "group-avatar-fixture"
		acting := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
		identity := app.MessageIdentity{DeviceID: device, Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}
		requestCtx := app.WithMessageIdentity(acting, identity)
		requestCtx = matrixclient.WithSession(requestCtx, matrixclient.Session{ActorID: actor, DeviceID: device, Authority: identity.Authority})
		body := fmt.Sprintf(`{"is_direct":%t,"invite":[%q],"name":%q,"initial_state":[{"type":"m.room.avatar","content":{"url":%q}}]}`,
			direct, ids.User(partner), name, ids.Media(locator))
		req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/_matrix/client/v3/createRoom", strings.NewReader(body))
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, req)
		return reply
	}
	stage := func(actor uuid.UUID, mime, format string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		locator := uuid.New()
		file := locator
		var bucket uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket($1)`, actor).Scan(&bucket))
		hash := sha256.Sum256([]byte(locator.String()))
		_, err := pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,32,true)`, hash[:], locator.String())
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 VALUES($1,$2,$3,$4,32,'avatar',jsonb_build_object('format',$5::text,'format_version',1),$6)`, file, bucket, hash[:], mime, format, actor)
		require.NoError(t, err)
		require.NoError(t, store.CompleteMatrixUpload(conversationCreateActor(ctx, actor), app.UploadClaims{FileID: locator, Bucket: bucket}, file, ids.Media(locator)))
		return locator, file
	}

	locator, source := stage(creator, "image/png", "png")
	otherLocator, _ := stage(outsider, "image/png", "png")
	notImage, _ := stage(creator, "application/pdf", "pdf")
	before := conversationEntityCount(t, pool)
	for _, tc := range []struct {
		locator uuid.UUID
		name    string
		status  int
	}{
		{uuid.New(), "Missing locator", http.StatusNotFound},
		{otherLocator, "Foreign upload", http.StatusNotFound},
		{notImage, "PDF as avatar", http.StatusBadRequest},
	} {
		got := roomRequest(creator, peer, tc.locator, tc.name, false)
		require.Equal(t, tc.status, got.Code, got.Body.String())
		require.NotContains(t, got.Body.String(), "room_id")
		require.Equal(t, before, conversationEntityCount(t, pool), "a refused avatar rolls back the group room")
	}
	var roomOptions []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT options FROM entity_type_config WHERE entity_type='room'`).Scan(&roomOptions))
	_, err := pool.Exec(ctx, `UPDATE entity_type_config
 SET options=jsonb_set(options,'{storage,default_bucket,max_file_size}','31'::jsonb)
 WHERE entity_type='room'`)
	require.NoError(t, err)
	got := roomRequest(creator, peer, locator, "A named group", false)
	require.Equal(t, http.StatusOK, got.Code, "copy ignores the destination bucket's upload size limit: %s", got.Body.String())
	_, err = pool.Exec(ctx, `UPDATE entity_type_config SET options=$1::jsonb WHERE entity_type='room'`, roomOptions)
	require.NoError(t, err)
	var formed struct {
		RoomID string `json:"room_id"`
	}
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &formed))
	room, err := ids.ParseRoom(formed.RoomID)
	require.NoError(t, err)
	require.Equal(t, before+1, conversationEntityCount(t, pool))
	var avatar uuid.UUID
	var loc, matches bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT copied.id,
 EXISTS(SELECT FROM link l WHERE l.id=$2 AND l.owner_entity_id=$1 AND l.file_id=copied.id
 AND l.role=public.link_protocol_role('mxc_avatar') AND l.uri=$4),
 copied.bucket_id=entity_bucket($1) AND copied.content_hash=original.content_hash AND copied.attachment_state='attached'
 FROM profile p JOIN file copied ON copied.id=p.avatar_file_id AND copied.owner_entity_id=p.entity_id
 JOIN file original ON original.id=$3 WHERE p.entity_id=$1`,
		room, locator, source, "mxc://core/"+locator.String()).Scan(&avatar, &loc, &matches))
	require.NotEqual(t, source, avatar, "the new room owns its own file")
	require.True(t, loc, "the requested locator now names the profile slot")
	require.True(t, matches, "the one file copy shares the blob and uses the room bucket")

	peerCtx := conversationCreateActor(ctx, peer)
	read, err := store.ReadMatrixMedia(peerCtx, locator)
	require.NoError(t, err)
	require.Equal(t, fileverdict.MatrixRead{FileID: avatar, CanRead: true}, read)
	found, err := store.ProjectedNodes(peerCtx, app.ProjectionQuery{ActorID: peer, IDs: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, &locator, found[0].AvatarLocatorID)
	read, err = store.ReadMatrixMedia(conversationCreateActor(ctx, outsider), locator)
	require.NoError(t, err)
	require.Empty(t, read)

	got = roomRequest(creator, peer, locator, "Another group", false)
	require.Equal(t, http.StatusNotFound, got.Code, got.Body.String())
	require.Equal(t, before+1, conversationEntityCount(t, pool), "consumed locators cannot create a second group")

	set := func(source *uuid.UUID, expected uuid.UUID) {
		t.Helper()
		require.NoError(t, store.writeRoomMessage(conversationCreateActor(ctx, creator), func(ctx context.Context, bound *BoundStore) error {
			canonical, err := bound.SetMatrixRoomAvatar(ctx, room, source)
			require.Equal(t, expected, canonical)
			return err
		}))
	}
	set(&locator, locator)
	replacement, _ := stage(creator, "image/png", "png")
	creatorCtx := conversationCreateActor(ctx, creator)
	t.Run("failed update preserves the previous avatar and the private upload", func(t *testing.T) {
		for _, query := range []string{"CurrentMatrixRoomAvatar", "FindStagedMatrixRoomAvatar", "SetProfileSlotFile", "ReadableFileSources", "ReferenceAdmittedFiles", "RetireSupersededMatrixRoomAvatars", "ReleaseOwnerFile"} {
			t.Run(query, func(t *testing.T) {
				writeCtx, cancel := context.WithCancel(creatorCtx)
				defer cancel()
				trace := &c3Step4CancelQuery{needle: "-- name: " + query + " ", cancel: cancel}
				configuration := pool.Config()
				configuration.ConnConfig.Tracer = trace
				faultPool, err := pgxpool.NewWithConfig(t.Context(), configuration)
				require.NoError(t, err)
				defer faultPool.Close()
				withFault := NewStore(pgscope.New(faultPool), deploymentconfig.DefaultCorePolicy())
				err = withFault.writeRoomMessage(writeCtx, func(ctx context.Context, tx *BoundStore) error {
					_, err := tx.SetMatrixRoomAvatar(ctx, room, &replacement)
					return err
				})
				require.True(t, trace.fired.Load())
				require.Error(t, err)
				old, err := store.ReadMatrixMedia(peerCtx, locator)
				require.NoError(t, err)
				require.Equal(t, fileverdict.MatrixRead{FileID: avatar, CanRead: true}, old)
				unpublished, err := store.ReadMatrixMedia(peerCtx, replacement)
				require.NoError(t, err)
				require.Empty(t, unpublished)
			})
		}
	})
	trace := &writeEntryTrace{}
	tracedConfig := pool.Config()
	tracedConfig.ConnConfig.Tracer = trace
	tracedPool, err := pgxpool.NewWithConfig(ctx, tracedConfig)
	require.NoError(t, err)
	t.Cleanup(tracedPool.Close)
	tracedStore := NewStore(pgscope.New(tracedPool), deploymentconfig.DefaultCorePolicy())
	require.NoError(t, tracedStore.writeRoomMessage(creatorCtx, func(ctx context.Context, tx *BoundStore) error {
		canonical, err := tx.SetMatrixRoomAvatar(ctx, room, &replacement)
		require.Equal(t, replacement, canonical)
		return err
	}))
	executed := strings.Join(trace.queries, "\n")
	require.Equal(t, 1, strings.Count(executed, "-- name: OwnerTexts "))
	require.Equal(t, 1, strings.Count(executed, "-- name: ReleaseOwnerFile "))
	read, err = store.ReadMatrixMedia(peerCtx, locator)
	require.NoError(t, err)
	require.Empty(t, read, "the previous group avatar no longer resolves")
	var retained bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)`, room, avatar).Scan(&retained))
	require.False(t, retained, "the old file's last room reference was released")
	read, err = store.ReadMatrixMedia(peerCtx, replacement)
	require.NoError(t, err)
	replacementFile := read.FileID
	require.NotEqual(t, uuid.Nil, replacementFile)
	_, err = pool.Exec(ctx, `UPDATE profile SET description=$2,updated_at=now() WHERE entity_id=$1`, room, "/api/files/"+replacementFile.String())
	require.NoError(t, err)
	set(nil, uuid.Nil)
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)`, room, replacementFile).Scan(&retained))
	require.True(t, retained, "clearing the avatar preserves the room's inline reference")
	read, err = store.ReadMatrixMedia(peerCtx, replacement)
	require.NoError(t, err)
	require.Empty(t, read)
	found, err = store.ProjectedNodes(peerCtx, app.ProjectionQuery{ActorID: peer, IDs: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Nil(t, found[0].AvatarLocatorID)
	require.Equal(t, "A named group", found[0].Name)

	got = roomRequest(creator, peer, otherLocator, "Ignored direct name", true)
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &formed))
	direct, err := ids.ParseRoom(formed.RoomID)
	require.NoError(t, err)
	var profile bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM profile WHERE entity_id=$1)`, direct).Scan(&profile))
	require.False(t, profile, "direct rooms derive the peer face")

	unnamed, err := handler.Conversations.CreateConversation(creatorCtx, app.CreateConversationInput{Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	require.ErrorIs(t, store.writeRoomMessage(creatorCtx, func(ctx context.Context, bound *BoundStore) error {
		_, err := bound.SetMatrixRoomAvatar(ctx, unnamed, &otherLocator)
		return err
	}), domain.ErrNotFound)
	require.NoError(t, store.writeRoomMessage(creatorCtx, func(ctx context.Context, bound *BoundStore) error {
		_, err := bound.SetMatrixRoomAvatar(ctx, unnamed, nil)
		return err
	}))
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM profile WHERE entity_id=$1)`, unnamed).Scan(&profile))
	require.False(t, profile, "an unnamed group without a photo stays profileless")
	photo, _ := stage(creator, "image/png", "png")
	set = func(source *uuid.UUID, expected uuid.UUID) {
		t.Helper()
		require.NoError(t, store.writeRoomMessage(creatorCtx, func(ctx context.Context, bound *BoundStore) error {
			canonical, err := bound.SetMatrixRoomAvatar(ctx, unnamed, source)
			require.Equal(t, expected, canonical)
			return err
		}))
	}
	set(&photo, photo)
	found, err = store.ProjectedNodes(peerCtx, app.ProjectionQuery{ActorID: peer, IDs: []uuid.UUID{unnamed}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, "", found[0].Name, "a photo needs no name")
	require.Equal(t, &photo, found[0].AvatarLocatorID)

	photo, _ = stage(creator, "image/png", "png")
	got = roomRequest(creator, peer, photo, "", false)
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &formed))
	created, err := ids.ParseRoom(formed.RoomID)
	require.NoError(t, err)
	var name *string
	var hasPhoto bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT display_name,avatar_file_id IS NOT NULL FROM profile WHERE entity_id=$1`, created).Scan(&name, &hasPhoto))
	require.Nil(t, name)
	require.True(t, hasPhoto, "a group created with a photo and no name keeps the photo")
}
