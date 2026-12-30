package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixChatFactsAreTransactionalAndReplaySafe(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	sender, subject := convOtherActor(t, pool, "chat-fact-sender", "Chat fact sender")
	peer, _ := convOtherActor(t, pool, "chat-fact-peer", "Chat fact peer")
	room := convRoom(t, pool, sender, peer, false)
	faults := &convStorageFaults{}
	requestConfig := pool.Config()
	requestConfig.ConnConfig.Tracer = faults
	requestPool, err := pgxpool.NewWithConfig(t.Context(), requestConfig)
	require.NoError(t, err)
	t.Cleanup(requestPool.Close)
	stack := newMatrixMediaStack(t, requestPool, matrixMediaStackPrincipals{
		"uploader": {Subject: subject, RequesterID: sender, EffectiveID: sender, DeviceID: "CHAT-FACT"},
	})
	message := []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"hello","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(peer)))
	query := "InsertOutbox"
	faults.query.Store(&query)
	stack.send(t, room, "chat-fact", message, http.StatusInternalServerError)
	faults.query.Store(nil)
	var persisted int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM message WHERE scope_id=$1`, room).Scan(&persisted))
	require.Zero(t, persisted, "failed enqueue must roll back the message")
	first := stack.send(t, room, "chat-fact", message, http.StatusOK)
	require.Equal(t, first, stack.send(t, room, "chat-fact", message, http.StatusOK))
	stack.redact(t, room, first, "remove-fact")
	stack.redact(t, room, first, "remove-fact")
	stack.redact(t, room, first, "remove-already-redacted")
	messageID, err := matrixclient.ParseEvent(first)
	require.NoError(t, err)

	rows, err := pool.Query(t.Context(), `SELECT payload,notification_intake_complete FROM outbox
 WHERE kind='chat.message.changed.v1' AND aggregate_id=$1 ORDER BY id`, room)
	require.NoError(t, err)
	defer rows.Close()
	for _, operation := range []string{"sent", "removed"} {
		require.True(t, rows.Next(), operation)
		var raw []byte
		var intakeComplete bool
		require.NoError(t, rows.Scan(&raw, &intakeComplete))
		require.False(t, intakeComplete)
		var fact struct {
			RoomID            uuid.UUID   `json:"room_id"`
			MessageID         uuid.UUID   `json:"message_id"`
			Operation         string      `json:"operation"`
			MentionedActorIDs []uuid.UUID `json:"mentioned_actor_ids"`
			Authoring         *bool       `json:"authoring"`
		}
		require.NoError(t, json.Unmarshal(raw, &fact))
		require.Equal(t, room, fact.RoomID)
		require.Equal(t, messageID, fact.MessageID)
		require.Equal(t, operation, fact.Operation)
		require.NotNil(t, fact.Authoring)
		if operation == "sent" {
			require.Equal(t, []uuid.UUID{peer}, fact.MentionedActorIDs)
		} else {
			require.Empty(t, fact.MentionedActorIDs)
		}
	}
	require.False(t, rows.Next(), "replays and repeated redactions cannot create additional facts")
	require.NoError(t, rows.Err())
}

func TestMatrixMediaUploadAttachesToOneRoomAndRedactionRetiresTheLastUse(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	uploader, uploaderSub := convOtherActor(t, pool, "media-uploader", "Media uploader")
	peer, peerSub := convOtherActor(t, pool, "media-peer", "Media peer")
	outsider, outsiderSub := convOtherActor(t, pool, "media-outsider", "Media outsider")
	faults := &convStorageFaults{}
	requestConfig := pool.Config()
	requestConfig.ConnConfig.Tracer = faults
	requestPool, err := pgxpool.NewWithConfig(t.Context(), requestConfig)
	require.NoError(t, err)
	t.Cleanup(requestPool.Close)
	stack := newMatrixMediaStack(t, requestPool, matrixMediaStackPrincipals{
		"uploader": {Subject: uploaderSub, RequesterID: uploader, EffectiveID: uploader, DeviceID: "UPLOADER"},
		"peer":     {Subject: peerSub, RequesterID: peer, EffectiveID: peer, DeviceID: "PEER"},
		"outsider": {Subject: outsiderSub, RequesterID: outsider, EffectiveID: outsider, DeviceID: "OUTSIDER"},
	})
	createRoom := func(invitee uuid.UUID, direct bool) uuid.UUID {
		t.Helper()
		body := []byte(fmt.Sprintf(`{"is_direct":%t,"invite":[%q],"name":"Attachments"}`, direct, stack.ids.User(invitee)))
		created := stack.call(t, stack.core, http.MethodPost, "/_matrix/client/v3/createRoom", "uploader", "application/json", body, http.StatusOK)
		room, err := stack.ids.ParseRoom(mediaStackField(t, created, "room_id"))
		require.NoError(t, err)
		var ownsBucket bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM storage_bucket WHERE entity_id=$1)`, room).Scan(&ownsBucket))
		require.True(t, ownsBucket, "the room must own its bucket on creation")
		return room
	}
	room := createRoom(peer, false)
	otherRoom := createRoom(outsider, true)

	cfg := stack.call(t, stack.file, http.MethodGet, "/_matrix/client/v1/media/config", "uploader", "", nil, http.StatusOK)
	require.JSONEq(t, `{"m.upload.size":52428800}`, string(cfg))
	stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload", "", "application/pdf", []byte("%PDF-unauthorized"), http.StatusUnauthorized)

	// Larger than both the ordinary 15 MiB uploader and 5 MiB platform buckets.
	pdf := bytes.Repeat([]byte("0"), 16<<20)
	copy(pdf, "%PDF-1.7\n")
	uploaded := stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename=report.pdf", "uploader", "application/pdf", pdf, http.StatusOK)
	uri := mediaStackField(t, uploaded, "content_uri")
	locator, err := stack.ids.ParseMedia(uri)
	require.NoError(t, err)

	var stage, stageOwner, stageBucket uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT f.id,l.owner_entity_id,f.bucket_id
 FROM link l JOIN file f ON f.id=l.file_id
 WHERE l.id=$1 AND l.uri=$2 AND f.attachment_state='never'`, locator, uri).Scan(&stage, &stageOwner, &stageBucket))
	require.Equal(t, uploader, stageOwner)
	require.Equal(t, uploader, stageBucket)
	download := "/_matrix/client/v1/media/download/" + stack.ids.Server + "/" + locator.String()
	require.Equal(t, pdf[:8], stack.call(t, stack.file, http.MethodGet, download, "uploader", "", nil, http.StatusPartialContent))
	stack.call(t, stack.file, http.MethodGet, download, "peer", "", nil, http.StatusNotFound)

	message := []byte(fmt.Sprintf(`{"msgtype":"m.file","body":"report.pdf","url":%q}`, uri))
	t.Run("storage failures cannot expose a staging upload", func(t *testing.T) {
		defer faults.query.Store(nil)
		for _, query := range []string{"MatrixMediaForSend", "ReadableFileSources", "AssociateMatrixMedia", "ReferenceAdmittedFiles"} {
			faults.query.Store(&query)
			stack.send(t, room, "fault-"+query, message, http.StatusInternalServerError)
			faults.query.Store(nil)
			var owner uuid.UUID
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT owner_entity_id FROM link WHERE id=$1`, locator).Scan(&owner))
			require.Equal(t, uploader, owner)
			stack.call(t, stack.file, http.MethodGet, download, "peer", "", nil, http.StatusNotFound)
		}
	})
	// Once associated, the locator has the same stored shape as an imported legacy link.
	const legacyRef = "imported-media"
	_, err = pool.Exec(t.Context(), `UPDATE link SET uri='mxc://legacy.test/'||$2 WHERE id=$1`, locator, legacyRef)
	require.NoError(t, err)
	first := stack.send(t, room, "first", message, http.StatusOK)
	file := assertMatrixMediaOccurrence(t, pool, room, locator)
	require.NotEqual(t, stage, file, "the room uses the file's copy in its own bucket")

	var quota *int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT quota_bytes FROM storage_bucket WHERE entity_id=$1`, room).Scan(&quota))
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=$2 WHERE entity_id=$1`, room, len(pdf))
	require.NoError(t, err)
	require.Equal(t, first, stack.send(t, room, "first", message, http.StatusOK))
	stack.send(t, room, "second", message, http.StatusBadRequest)
	var copies, messages int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT
 (SELECT count(*) FROM file WHERE bucket_id=$1), (SELECT count(*) FROM message WHERE scope_id=$1)`, room).Scan(&copies, &messages))
	require.Equal(t, 1, copies)
	require.Equal(t, 1, messages)
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=$2 WHERE entity_id=$1`, room, quota)
	require.NoError(t, err)

	query := "InsertMatrixMediaOccurrence"
	faults.query.Store(&query)
	stack.send(t, room, "second", message, http.StatusInternalServerError)
	faults.query.Store(nil)
	second := stack.send(t, room, "second", message, http.StatusOK)
	require.NotEqual(t, first, second)
	secondID, err := matrixclient.ParseEvent(second)
	require.NoError(t, err)
	var secondLocator uuid.UUID
	var copiedURI string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT m.media_locator_id, l.uri
 FROM message m JOIN link l ON l.id=m.media_locator_id WHERE m.id=$1`, secondID).Scan(&secondLocator, &copiedURI))
	secondFile := assertMatrixMediaOccurrence(t, pool, room, secondLocator)
	require.NotEqual(t, file, secondFile)
	require.Equal(t, secondFile, secondLocator)
	require.Equal(t, stack.ids.Media(secondLocator), copiedURI)
	uploaderContext := app.WithActor(t.Context(), app.ActorContext{Requester: uploader, Effective: uploader})
	legacy := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/private/rest/storage/file/by-reference?bucketId="+room.String()+"&ref="+legacyRef, nil)
	legacy.Header.Set(middleware.ForwardedActorIDHeader, peer.String())
	legacy.Header.Set("Range", "bytes=0-7")
	legacyResponse := httptest.NewRecorder()
	stack.legacyFile.ServeHTTP(legacyResponse, legacy)
	require.Equal(t, http.StatusPartialContent, legacyResponse.Code, legacyResponse.Body.String())
	require.Equal(t, pdf[:8], legacyResponse.Body.Bytes())
	var hashes int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*),count(DISTINCT content_hash) FROM file WHERE bucket_id=$1`, room).Scan(&copies, &hashes))
	require.Equal(t, 2, copies, "failed sends and retries leave no extra files")
	require.Equal(t, 1, hashes, "the two files share the uploaded blob")
	secondDownload := "/_matrix/client/v1/media/download/" + stack.ids.Server + "/" + secondLocator.String()
	otherRoomPath := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(otherRoom))
	stack.call(t, stack.core, http.MethodPut, otherRoomPath+"/send/m.room.message/denied-forward",
		"outsider", "application/json", message, http.StatusNotFound)
	forwarded := stack.send(t, otherRoom, "different-room", message, http.StatusOK)
	require.Equal(t, forwarded, stack.send(t, otherRoom, "different-room", message, http.StatusOK))
	forwardedID, err := matrixclient.ParseEvent(forwarded)
	require.NoError(t, err)
	var forwardedLocator uuid.UUID
	var forwardedURI string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT m.media_locator_id,l.uri
 FROM message m JOIN link l ON l.id=m.media_locator_id WHERE m.id=$1`, forwardedID).Scan(&forwardedLocator, &forwardedURI))
	forwardedFile := assertMatrixMediaOccurrence(t, pool, otherRoom, forwardedLocator)
	require.Equal(t, forwardedFile, forwardedLocator)
	require.NotEqual(t, file, forwardedFile)
	require.Equal(t, stack.ids.Media(forwardedLocator), forwardedURI)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*),count(DISTINCT content_hash) FROM file
 WHERE id=ANY($1::uuid[])`, []uuid.UUID{file, forwardedFile}).Scan(&copies, &hashes))
	require.Equal(t, 2, copies)
	require.Equal(t, 1, hashes)
	forwardedDownload := "/_matrix/client/v1/media/download/" + stack.ids.Server + "/" + forwardedLocator.String()
	stack.call(t, stack.file, http.MethodGet, download, "outsider", "", nil, http.StatusNotFound)
	stack.call(t, stack.file, http.MethodGet, forwardedDownload, "peer", "", nil, http.StatusNotFound)
	require.Equal(t, pdf[:8], stack.call(t, stack.file, http.MethodGet, download, "peer", "", nil, http.StatusPartialContent))
	require.Equal(t, pdf[:8], stack.call(t, stack.file, http.MethodGet, forwardedDownload, "outsider", "", nil, http.StatusPartialContent))
	const syncPath = "/_matrix/client/v3/sync"
	joined := stack.call(t, stack.core, http.MethodGet, syncPath, "peer", "", nil, http.StatusOK)
	require.Contains(t, string(joined), first)
	require.Contains(t, string(joined), second)
	require.Contains(t, string(joined), uri)
	require.Contains(t, string(joined), stack.ids.Media(secondLocator))
	require.Contains(t, string(joined), `"filename":"report.pdf"`, "the upload's name reaches readers")

	replacement := []byte("%PDF-2.0\nreplacement contents")
	_, err = stack.ingest.ReplaceTrustedContent(uploaderContext, file, bytes.NewReader(replacement))
	require.NoError(t, err)
	require.Equal(t, replacement[:8], stack.call(t, stack.file, http.MethodGet, download, "peer", "", nil, http.StatusPartialContent))
	require.Equal(t, pdf[:8], stack.call(t, stack.file, http.MethodGet, secondDownload, "peer", "", nil, http.StatusPartialContent))

	t.Run("failed redaction retains the visible occurrence", func(t *testing.T) {
		defer faults.query.Store(nil)
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room)) + "/redact/" + url.PathEscape(first) + "/fault"
		for _, query := range []string{"ClearRedactedMatrixMedia", "RetireUnusedMatrixMedia", "ReleaseOwnerFile"} {
			faults.query.Store(&query)
			stack.call(t, stack.core, http.MethodPut, path, "uploader", "application/json", []byte("{}"), http.StatusInternalServerError)
			faults.query.Store(nil)
			require.Equal(t, file, assertMatrixMediaOccurrence(t, pool, room, locator))
		}
	})

	// The replacement gave the first file a blob of its own; the forwarded copy shares the original upload's blob.
	var firstBlob, sharedBlob []byte
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (SELECT content_hash FROM file WHERE id=$1),(SELECT content_hash FROM file WHERE id=$2)`,
		file, forwardedFile).Scan(&firstBlob, &sharedBlob))
	require.NotEqual(t, firstBlob, sharedBlob)
	stack.redact(t, room, first, "first")
	stack.call(t, stack.file, http.MethodGet, download, "peer", "", nil, http.StatusNotFound)
	require.Equal(t, pdf[:8], stack.call(t, stack.file, http.MethodGet, forwardedDownload, "outsider", "", nil, http.StatusPartialContent))
	require.Equal(t, pdf[:8], stack.call(t, stack.file, http.MethodGet, secondDownload, "peer", "", nil, http.StatusPartialContent))
	var retired bool
	retiredMedia := `SELECT NOT EXISTS(SELECT FROM link WHERE id=$1) AND NOT EXISTS(SELECT FROM file WHERE id=$2)
 AND NOT EXISTS(SELECT FROM message WHERE media_locator_id=$1 OR media_file_id=$2)
 AND EXISTS(SELECT FROM blob WHERE content_hash=$3 AND committed)`
	require.NoError(t, pool.QueryRow(t.Context(), retiredMedia, locator, file, firstBlob).Scan(&retired))
	require.True(t, retired, "redacting the first occurrence's last use deletes its locator and file row; its current blob stays")
	// Imported room text can still share the second file with its Matrix message.
	_, err = pool.Exec(t.Context(), `UPDATE profile SET description=$2 WHERE entity_id=$1`, room, "/api/files/"+secondFile.String())
	require.NoError(t, err)
	stack.redact(t, room, second, "second")
	stack.call(t, stack.file, http.MethodGet, secondDownload, "peer", "", nil, http.StatusNotFound)
	var retained bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)`, room, secondFile).Scan(&retained))
	require.True(t, retained, "remaining room text retains its file reference")

	// Two messages may use one media file, as an imported room's may: it stays until its last use is redacted.
	var sharing uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,media_file_id,media_locator_id)
 SELECT scope_id,(SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=m.scope_id),kind_id,sender_id,payload,media_file_id,media_locator_id
 FROM message m WHERE id=$1 RETURNING id`, forwardedID).Scan(&sharing))
	stack.redact(t, otherRoom, forwarded, "forwarded")
	require.Equal(t, forwardedFile, assertMatrixMediaOccurrence(t, pool, otherRoom, forwardedLocator), "the other message keeps the media")
	stack.redact(t, otherRoom, matrixclient.Event(sharing), "sharing")
	require.NoError(t, pool.QueryRow(t.Context(), retiredMedia, forwardedLocator, forwardedFile, sharedBlob).Scan(&retired))
	require.True(t, retired, "redacting the last use deletes the locator and file row; the shared blob stays")
}

// TestCreatorReadsTheirOwnMediaAfterLeavingOverHTTP runs through the served Matrix media and file routes: after both
// participants leave the room, its uploader still downloads the attachment by its MXC locator and by /api/files while the
// other former participant is refused, and the uploader's never-attached upload past the staging grace still downloads.
func TestCreatorReadsTheirOwnMediaAfterLeavingOverHTTP(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	uploader, uploaderSub := convOtherActor(t, pool, "leaving-uploader", "Leaving uploader")
	peer, peerSub := convOtherActor(t, pool, "leaving-peer", "Leaving peer")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: uploaderSub, RequesterID: uploader, EffectiveID: uploader, DeviceID: "UPLOADER"},
		"peer":     {Subject: peerSub, RequesterID: peer, EffectiveID: peer, DeviceID: "PEER"},
	})
	created := stack.call(t, stack.core, http.MethodPost, "/_matrix/client/v3/createRoom", "uploader", "application/json",
		[]byte(fmt.Sprintf(`{"is_direct":false,"invite":[%q],"name":"Leaving"}`, stack.ids.User(peer))), http.StatusOK)
	room, err := stack.ids.ParseRoom(mediaStackField(t, created, "room_id"))
	require.NoError(t, err)
	upload := func(name string) (string, string) {
		t.Helper()
		uri := mediaStackField(t, stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename="+name+".pdf",
			"uploader", "application/pdf", []byte("%PDF-1.7\n"+name), http.StatusOK), "content_uri")
		locator, err := stack.ids.ParseMedia(uri)
		require.NoError(t, err)
		return uri, "/_matrix/client/v1/media/download/" + stack.ids.Server + "/" + locator.String()
	}
	uri, download := upload("attached")
	stack.send(t, room, "attachment", []byte(fmt.Sprintf(`{"msgtype":"m.file","body":"attached.pdf","url":%q}`, uri)), http.StatusOK)
	locator, err := stack.ids.ParseMedia(uri)
	require.NoError(t, err)
	file := "/api/files/" + assertMatrixMediaOccurrence(t, pool, room, locator).String()
	stack.call(t, stack.file, http.MethodGet, download, "peer", "", nil, http.StatusPartialContent)
	for _, participant := range []string{"peer", "uploader"} {
		stack.call(t, stack.core, http.MethodPost, "/_matrix/client/v3/rooms/"+url.PathEscape(stack.ids.Room(room))+"/leave",
			participant, "application/json", []byte("{}"), http.StatusOK)
	}
	stack.call(t, stack.file, http.MethodGet, download, "peer", "", nil, http.StatusNotFound)
	stack.call(t, stack.file, http.MethodGet, download, "uploader", "", nil, http.StatusPartialContent)
	byID := func(actor uuid.UUID) int { // the file container behind ForwardAuth, which forwards the resolved actor
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, file, nil)
		request.Header.Set(middleware.ForwardedActorIDHeader, actor.String())
		response := httptest.NewRecorder()
		stack.legacyFile.ServeHTTP(response, request)
		return response.Code
	}
	require.Equal(t, http.StatusForbidden, byID(peer))
	require.Equal(t, http.StatusOK, byID(uploader))

	_, staged := upload("staged")
	_, err = pool.Exec(t.Context(), `UPDATE file f SET created_at=now()-interval '2 days',touched_at=now()-interval '2 days'
 FROM link l WHERE l.file_id=f.id AND l.owner_entity_id=$1 AND f.attachment_state='never'`, uploader)
	require.NoError(t, err)
	stack.call(t, stack.file, http.MethodGet, staged, "uploader", "", nil, http.StatusPartialContent)
	stack.call(t, stack.file, http.MethodGet, staged, "peer", "", nil, http.StatusNotFound)
}

// TestMatrixMediaServesStockClientContentAsSent sends each app's exact media content through the served upload, send
// and event routes: the other member reads Element Classic iOS file blocks, an Element X formatted caption, an
// Element X voice note with its waveform and an Element X image's info as sent, under the file's own facts.
func TestMatrixMediaServesStockClientContentAsSent(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	uploader, uploaderSub := convOtherActor(t, pool, "keeping-uploader", "Keeping uploader")
	peer, peerSub := convOtherActor(t, pool, "keeping-peer", "Keeping peer")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: uploaderSub, RequesterID: uploader, EffectiveID: uploader, DeviceID: "UPLOADER"},
		"peer":     {Subject: peerSub, RequesterID: peer, EffectiveID: peer, DeviceID: "PEER"},
	})
	created := stack.call(t, stack.core, http.MethodPost, "/_matrix/client/v3/createRoom", "uploader", "application/json",
		[]byte(fmt.Sprintf(`{"is_direct":true,"invite":[%q]}`, stack.ids.User(peer))), http.StatusOK)
	room, err := stack.ids.ParseRoom(mediaStackField(t, created, "room_id"))
	require.NoError(t, err)
	upload := func(name, mime string, data []byte) string {
		t.Helper()
		return mediaStackField(t, stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename="+name,
			"uploader", mime, data, http.StatusOK), "content_uri")
	}
	pdf := upload("a.pdf", "application/pdf", []byte("%PDF-1.7\na"))
	caption := upload("b.pdf", "application/pdf", []byte("%PDF-1.7\nb"))
	voice := upload("voice.ogg", "audio/ogg", append(append([]byte("OggS"), make([]byte, 24)...), "OpusHead\x01\x01"...))
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewGray(image.Rect(0, 0, 64, 32))))
	photo := upload("photo.png", "image/png", picture.Bytes())
	thumbnail := upload("thumbnail.png", "image/png", picture.Bytes())
	iosFile := fmt.Sprintf(`{"size":10,"name":"a.pdf","url":%q,"mimetype":"application/pdf"}`, pdf)
	audio := `{"duration":2140,"waveform":[0,256,1024]}`
	for _, tc := range []struct {
		name, content string
		served        map[string]string
	}{
		{"Element Classic iOS file", fmt.Sprintf(`{"msgtype":"m.file","body":"a.pdf","url":%q,"info":{"mimetype":"application/pdf","size":10},"org.matrix.msc1767.text":"a.pdf","org.matrix.msc1767.file":%s}`, pdf, iosFile),
			map[string]string{"msgtype": `"m.file"`, "org.matrix.msc1767.text": `"a.pdf"`, "org.matrix.msc1767.file": iosFile}},
		{"Element X formatted caption", fmt.Sprintf(`{"msgtype":"m.file","body":"see *this*","format":"org.matrix.custom.html","formatted_body":"see <em>this</em>","filename":"b.pdf","url":%q,"info":{"mimetype":"application/pdf","size":10},"m.mentions":{}}`, caption),
			map[string]string{"body": `"see *this*"`, "format": `"org.matrix.custom.html"`, "formatted_body": `"see <em>this</em>"`}},
		{"Element X voice", fmt.Sprintf(`{"msgtype":"m.audio","body":"voice.ogg","url":%q,"info":{"duration":2140,"mimetype":"audio/ogg","size":38},"org.matrix.msc1767.audio":%s,"org.matrix.msc3245.voice":{},"m.mentions":{}}`, voice, audio),
			map[string]string{"msgtype": `"m.audio"`, "org.matrix.msc1767.audio": audio, "org.matrix.msc3245.voice": `{}`}},
		{"Element X image", fmt.Sprintf(`{"msgtype":"m.image","body":"photo.png","url":%q,"info":{"mimetype":"image/jpeg","size":1,"w":64,"h":32,"thumbnail_url":%q,"thumbnail_info":{"mimetype":"image/png","size":%d,"w":64,"h":32},"xyz.amorgan.blurhash":"LEHV6nWB2yk8","is_animated":false}}`, photo, thumbnail, picture.Len()),
			map[string]string{"info": fmt.Sprintf(`{"mimetype":"image/png","size":%d,"xyz.amorgan.blurhash":"LEHV6nWB2yk8","is_animated":false}`, picture.Len())}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := stack.send(t, room, strings.ReplaceAll(tc.name, " ", "-"), []byte(tc.content), http.StatusOK)
			read := stack.call(t, stack.core, http.MethodGet, "/_matrix/client/v3/rooms/"+url.PathEscape(stack.ids.Room(room))+
				"/event/"+url.PathEscape(event), "peer", "", nil, http.StatusOK)
			var served struct {
				Content map[string]json.RawMessage `json:"content"`
			}
			require.NoError(t, json.Unmarshal(read, &served))
			for key, value := range tc.served {
				require.JSONEq(t, value, string(served.Content[key]), key)
			}
		})
	}
}

func TestMatrixEditRequiresCurrentContributionAndOriginalSender(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	author, authorSub := convOtherActor(t, pool, "edit-author", "Edit author")
	peer, peerSub := convOtherActor(t, pool, "edit-peer", "Edit peer")
	room := convRoom(t, pool, author, peer, false)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: authorSub, RequesterID: author, EffectiveID: author, DeviceID: "AUTHOR"},
		"peer":     {Subject: peerSub, RequesterID: peer, EffectiveID: peer, DeviceID: "PEER"},
	})
	message := []byte(`{"msgtype":"m.text","body":"before"}`)
	original := stack.send(t, room, "original", message, http.StatusOK)
	edit := []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"* corrected","m.new_content":{"msgtype":"m.text","body":"corrected"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, original))
	accepted := stack.send(t, room, "own-edit", edit, http.StatusOK)
	joined := stack.call(t, stack.core, http.MethodGet, "/_matrix/client/v3/sync", "peer", "", nil, http.StatusOK)
	require.Contains(t, string(joined), accepted)
	require.Contains(t, string(joined), `"m.new_content":{"body":"corrected"`)
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room)) + "/send/m.room.message/other-edit"
	stack.call(t, stack.core, http.MethodPut, path, "peer", "application/json", edit, http.StatusForbidden)

	// Leave ordinary sending available so only the independent CONTRIBUTE demand can refuse the edit.
	updated, err := pool.Exec(t.Context(), `UPDATE grant_rule SET privilege='CREATE_MESSAGE'
 WHERE target_type='room' AND privilege='CONTRIBUTE'`)
	require.NoError(t, err)
	require.Positive(t, updated.RowsAffected())
	pool.Reset() // a type-level grant row is built once per backend: ask on a fresh one
	stack.send(t, room, "still-can-send", message, http.StatusOK)
	stack.send(t, room, "edit-without-contribute", edit, http.StatusForbidden)
}

func TestMatrixEditRedactionUsesTheExistingRoomAuthority(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	author, authorSub := convOtherActor(t, pool, "redaction-author", "Edit author")
	peer, peerSub := convOtherActor(t, pool, "redaction-peer", "Ordinary member")
	outsider, outsiderSub := convOtherActor(t, pool, "redaction-outsider", "Outsider")
	room, otherRoom := convRoom(t, pool, author, peer, false), convRoom(t, pool, author, peer, false)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: authorSub, RequesterID: author, EffectiveID: author, DeviceID: "AUTHOR"},
		"peer":     {Subject: peerSub, RequesterID: peer, EffectiveID: peer, DeviceID: "PEER"},
		"outsider": {Subject: outsiderSub, RequesterID: outsider, EffectiveID: outsider, DeviceID: "OUTSIDER"},
	})
	message := stack.send(t, room, "original-redaction-proof", []byte(`{"msgtype":"m.text","body":"original"}`), http.StatusOK)
	edit := []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, message))
	replacement := stack.send(t, room, "replacement-redaction-proof", edit, http.StatusOK)
	redact := func(where uuid.UUID, token, event string, status int) {
		t.Helper()
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(where)) + "/redact/" + url.PathEscape(event) + "/proof"
		stack.call(t, stack.core, http.MethodPut, path, token, "application/json", []byte(`{}`), status)
	}
	redact(room, "outsider", replacement, http.StatusForbidden)
	redact(room, "peer", replacement, http.StatusForbidden)
	redact(otherRoom, "uploader", replacement, http.StatusForbidden)
	redact(room, "uploader", matrixclient.Event(uuid.New()), http.StatusForbidden)
	for where, badEdit := range map[uuid.UUID][]byte{
		otherRoom: edit,
		room:      bytes.Replace(edit, []byte(message), []byte(matrixclient.Event(uuid.New())), 1),
	} {
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(where)) + "/send/m.room.message/invalid-root"
		stack.call(t, stack.core, http.MethodPut, path, "uploader", "application/json", badEdit, http.StatusForbidden)
	}

	_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 VALUES($1,$2,'admin','user','room')`, peer, room)
	require.NoError(t, err)
	redact(room, "peer", replacement, http.StatusOK)
	original, err := matrixclient.ParseEvent(message)
	require.NoError(t, err)
	var facts int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox
 WHERE kind=$1 AND aggregate_id=$2 AND payload->>'message_id'=$3`,
		app.NativeMessageTextChangedKind, room, original.String()).Scan(&facts))
	require.Equal(t, 2, facts, "only the accepted edit and its removal signal the original")
}

func TestMatrixProfileShowsAnAvatarAttachedAfterImport(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	owner, subject := convOtherActor(t, pool, "avatar-owner", "Avatar owner")
	viewer, viewerSubject := convOtherActor(t, pool, "avatar-viewer", "Avatar viewer")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"owner":  {Subject: subject, RequesterID: owner, EffectiveID: owner, DeviceID: "AVATAR-OWNER"},
		"viewer": {Subject: viewerSubject, RequesterID: viewer, EffectiveID: viewer, DeviceID: "AVATAR-VIEWER"},
	})
	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewGray(image.Rect(0, 0, 400, 400))))
	staged := stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename=avatar.png",
		"owner", "image/png", pngBytes.Bytes(), http.StatusOK)
	file, err := stack.ids.ParseMedia(mediaStackField(t, staged, "content_uri"))
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	attachments := app.FileAttachService{Repository: stack.ingest.Publisher.(*postgres.Store)}
	attached, err := attachments.Attach(ctx, app.FileAttachment{Owner: owner, File: file, Destination: "avatar"})
	require.NoError(t, err)

	profile := "/_matrix/client/v3/profile/" + url.PathEscape(stack.ids.User(owner))
	face := stack.call(t, stack.core, http.MethodGet, profile, "viewer", "", nil, http.StatusOK)
	mxc := mediaStackField(t, face, "avatar_url")
	locator, err := stack.ids.ParseMedia(mxc)
	require.NoError(t, err)
	download := "/_matrix/client/v1/media/download/" + stack.ids.Server + "/"
	require.Equal(t, pngBytes.Bytes()[:8], stack.call(t, stack.file, http.MethodGet, download+locator.String(),
		"viewer", "", nil, http.StatusPartialContent))

	// Remove the fixture's public face grants while the avatar remains attached.
	_, err = pool.Exec(t.Context(), `DELETE FROM grant_rule g USING criterion c WHERE g.criterion=c.id AND g.target_type='user'
 AND c.audience IN ('anonymous','registered') AND g.privilege IN ('READ','READ_META')`)
	require.NoError(t, err)
	pool.Reset()
	stack.call(t, stack.core, http.MethodGet, profile, "viewer", "", nil, http.StatusNotFound)
	stack.call(t, stack.file, http.MethodGet, download+locator.String(), "viewer", "", nil, http.StatusNotFound)
	require.NoError(t, attachments.Detach(ctx, owner, attached, "avatar"))
	face = stack.call(t, stack.core, http.MethodGet, profile, "owner", "", nil, http.StatusOK)
	require.NotContains(t, string(face), "avatar_url")
	stack.call(t, stack.file, http.MethodGet, download+locator.String(), "viewer", "", nil, http.StatusNotFound)
}

type matrixMediaStack struct {
	core, file, legacyFile http.Handler
	ids                    matrixclient.MatrixIDs
	ingest                 *app.FileIngestService
	sessions               *middleware.SessionConfig
	replica                func(*testing.T) http.Handler // a second Core over the same database and Redis
}

func newMatrixMediaStack(t *testing.T, pool *pgxpool.Pool, principals matrixMediaStackPrincipals) matrixMediaStack {
	t.Helper()
	ctx := t.Context()
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	system, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	for token, p := range principals {
		p.ClientID, p.ConsentRequestID = "element-web", uuid.New()
		principals[token] = p
		grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: p.ClientID, ConsentRequestID: p.ConsentRequestID},
			RequesterID: p.RequesterID, EffectiveID: p.EffectiveID, Subject: p.Subject, DeviceID: p.DeviceID}
		actor := app.WithActor(ctx, app.ActorContext{Requester: p.RequesterID, Effective: p.EffectiveID})
		state, err := store.DeviceGrants().ClaimDeviceGrant(actor, grant)
		require.NoError(t, err)
		require.Equal(t, app.DeviceGrantClaiming, state)
		require.NoError(t, store.DeviceGrants().PromoteDeviceGrant(actor, grant))
	}
	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	require.NoError(t, redis.Ping(ctx).Err())
	auth := &middleware.SessionConfig{Store: redisadapter.NewStore(redis, time.Hour, time.Hour),
		CookieName: "alkemio-matrix-media", Key: []byte(strings.Repeat("s", 32)), IdleTTL: time.Hour}
	cfg := &config.Config{
		Identity: config.Identity{PublicBaseURL: "https://platform.test"},
		Matrix: config.Matrix{ServerName: "platform.test", PublicHomeserverURL: "https://platform.test",
			MaxRequestBytes: 1 << 20, Sync: config.MatrixSync{TokenKey: strings.Repeat("ab", 32), MaxWait: 30 * time.Second, DBSlots: 8}},
	}
	authConfig := buildAuthConfig(ctx, cfg, store, auth)
	logger := zap.NewNop()
	publicKey := coreUploadKey(t)
	uploads, err := uploadService(store, cfg)
	require.NoError(t, err)
	// replica starts one more Core's Matrix routes, with their own wake listeners, over the same database and Redis.
	replica := func(t *testing.T, check func(*matrixRuntime)) (http.Handler, chi.Router) {
		matrix, err := conversationMatrixRoutes(ctx, cfg, authConfig, store, source, redis, system, principals, nil, noHubOrigins{}, logger)
		require.NoError(t, err)
		check(matrix)
		core, internal := chi.NewRouter(), internalRouter(store, logger)
		matrix.mountPublic(core)
		require.NoError(t, mountCoreInternalGateway(internal, cfg, authConfig, store, uploads, matrix, http.NotFoundHandler(), logger))
		core.Handle("/_matrix/client/*", forwardMatrixTestRequests(internal, internal, false))
		return core, internal
	}
	core, internal := replica(t, func(matrix *matrixRuntime) {
		t.Run("startup requires an upload authority", func(t *testing.T) {
			for _, missing := range []*app.UploadService{nil, {}} {
				router := chi.NewRouter()
				err := mountCoreInternalGateway(router, cfg, authConfig, store, missing, matrix, http.NotFoundHandler(), logger)
				require.ErrorContains(t, err, "mount internal Matrix media: upload")
				require.Empty(t, router.Routes(), "a failed startup must not serve staging routes")
			}
		})
	})
	coreServer := httptest.NewUnstartedServer(internal)
	coreServer.Config = buildInternalServer(coreServer.Listener.Addr().String(), internal)
	coreServer.Start()
	t.Cleanup(coreServer.Close)
	file, ingest := matrixMediaFileRouter(t, pool, store, app.FileCachePolicy{MaxResidence: 168 * time.Hour, ReconcileInterval: 5 * time.Minute}, coreServer.URL, publicKey, system)
	return matrixMediaStack{core: core, file: forwardMatrixTestRequests(internal, file, true), ingest: ingest,
		ids: matrixclient.MatrixIDs{Server: cfg.Matrix.ServerName}, legacyFile: file, sessions: auth,
		replica: func(t *testing.T) http.Handler {
			core, _ := replica(t, func(*matrixRuntime) {})
			return core
		}}
}

func matrixMediaFileRouter(t *testing.T, pool *pgxpool.Pool, store *postgres.Store, cachePolicy app.FileCachePolicy,
	coreURL string, key ed25519.PublicKey, system uuid.UUID,
) (http.Handler, *app.FileIngestService) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	_, err := pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('matrix-media-test','fs',$1)`, root)
	require.NoError(t, err)
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	stages, _, err := storage.OpenStages(ctx, t.TempDir())
	require.NoError(t, err)
	cache, err := storage.NewCache(ctx, t.TempDir(), 32<<20, cachePolicy, store)
	require.NoError(t, err)
	targets := map[string]app.BlobStorage{"matrix-media-test": target}
	core, err := httpadapter.NewFileCoreClient(coreURL, time.Second)
	require.NoError(t, err)
	t.Cleanup(core.Close)
	verdicts, err := fileverdict.NewCoreVerdictClient(core)
	require.NoError(t, err)
	verifier, err := httpadapter.NewUploadTokenVerifier(map[string]ed25519.PublicKey{"core-upload-test": key})
	require.NoError(t, err)
	router := chi.NewRouter()
	ingest := &app.FileIngestService{Publisher: store, Contents: store, Staging: stages, Targets: targets}
	download := &app.FileDownloadService{Verdicts: verdicts, Repository: store, Cache: cache, Targets: targets, System: system}
	httpadapter.FileDownloadRoutes(router, download, zap.NewNop())
	require.NoError(t, httpadapter.MatrixMediaRoutes(router, httpadapter.MatrixMediaDeps{
		Core: core, Download: download,
		Ingest: ingest, UploadVerifier: verifier,
		Boundary:   matrixclient.BearerBoundary(),
		UploadBody: func(_ http.ResponseWriter, body io.ReadCloser, _ int64) io.ReadCloser { return body }, Logger: zap.NewNop(),
	}))
	return router, ingest
}

type matrixMediaStackPrincipals map[string]app.MatrixPrincipal

func (p matrixMediaStackPrincipals) Authenticate(_ context.Context, token string) (*app.MatrixPrincipal, error) {
	principal, found := p[token]
	if !found {
		return nil, app.ErrUnauthenticated
	}
	return &principal, nil
}

func (s matrixMediaStack) call(t *testing.T, router http.Handler, method, path, token, mime string, body []byte, status int) []byte {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(body))
	request.Header.Set("Origin", "https://app.element.io")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if mime != "" {
		request.Header.Set("Content-Type", mime)
	}
	if strings.Contains(path, "/media/download/") {
		request.Header.Set("Range", "bytes=0-7")
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, status, response.Code, "%s %s: %s", method, path, response.Body)
	return response.Body.Bytes()
}

func (s matrixMediaStack) send(t *testing.T, room uuid.UUID, txn string, content []byte, status int) string {
	t.Helper()
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(s.ids.Room(room)) + "/send/m.room.message/" + txn
	body := s.call(t, s.core, http.MethodPut, path, "uploader", "application/json", content, status)
	if status != http.StatusOK {
		return ""
	}
	return mediaStackField(t, body, "event_id")
}

func (s matrixMediaStack) redact(t *testing.T, room uuid.UUID, event, txn string) {
	t.Helper()
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(s.ids.Room(room)) + "/redact/" + url.PathEscape(event) + "/" + txn
	s.call(t, s.core, http.MethodPut, path, "uploader", "application/json", []byte("{}"), http.StatusOK)
}

func mediaStackField(t *testing.T, body []byte, field string) string {
	t.Helper()
	var fields map[string]string
	require.NoError(t, json.Unmarshal(body, &fields))
	require.NotEmpty(t, fields[field])
	return fields[field]
}

func assertMatrixMediaOccurrence(t *testing.T, pool *pgxpool.Pool, room, locator uuid.UUID) uuid.UUID {
	t.Helper()
	var file uuid.UUID
	var n int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT f.id,count(*)
 FROM link l JOIN file f ON f.id=l.file_id
 JOIN message m ON (m.scope_id,m.media_file_id,m.media_locator_id)=(l.owner_entity_id,f.id,l.id)
 WHERE l.id=$1 AND l.owner_entity_id=$2 AND f.bucket_id=$2 AND f.owner_entity_id=m.scope_id
 AND f.attachment_state='attached'
 GROUP BY f.id`, locator, room).Scan(&file, &n))
	require.Equal(t, 1, n)
	return file
}
