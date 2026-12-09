//go:build vips

package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func TestImporterExternalPicturesFetchOnceWithNativeDimensions(t *testing.T) {
	f := newImportFixture(t, "External image parent")
	var body bytes.Buffer
	require.NoError(t, png.Encode(&body, image.NewRGBA(image.Rect(0, 0, 12, 6))))
	var successes, failures, corrupt, vectors atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vector.svg" {
			vectors.Add(1)
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="12" height="6"></svg>`))
			return
		}
		if r.URL.Path == "/missing" {
			failures.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/corrupt" {
			corrupt.Add(1)
			_, _ = w.Write([]byte("a server error page is not an image"))
			return
		}
		successes.Add(1)
		_, _ = w.Write(body.Bytes())
	}))
	defer server.Close()
	success := f.fileVisual(t, f.users[0].ID, "avatar", server.URL+"/picture", nil)
	failure := f.fileVisual(t, f.spaces[2], "card", server.URL+"/missing", nil)
	invalid := f.fileVisual(t, f.spaces[3], "banner", server.URL+"/corrupt", nil)
	f.fileVisual(t, f.spaces[4], "card", server.URL+"/vector.svg", nil)
	f.bindDSNs(t)
	command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private fixture paths
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	require.EqualValues(t, 1, successes.Load())
	require.EqualValues(t, 1, failures.Load())
	require.EqualValues(t, 1, corrupt.Load())
	require.EqualValues(t, 1, vectors.Load())
	var id uuid.UUID
	var hash, mime, name string
	var stamp time.Time
	var size int64
	var ratio float64
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT f.id,encode(f.content_hash,'hex'),f.mime,f.name,f.created_at,f.size,(f.content_metadata->>'imageWidth')::numeric/(f.content_metadata->>'imageHeight')::numeric
 FROM profile p JOIN file f ON p.avatar_file_id=f.id AND f.owner_entity_id=p.entity_id
 WHERE p.entity_id=$1`, f.users[0].ID).Scan(&id, &hash, &mime, &name, &stamp, &size, &ratio))
	require.Equal(t, uuid.Version(7), id.Version())
	require.Equal(t, "image/png", mime)
	require.Equal(t, "avatar", name)
	require.Equal(t, time.Date(2013, 4, 5, 6, 7, 8, 0, time.UTC), stamp.UTC())
	require.EqualValues(t, body.Len(), size)
	require.EqualValues(t, 2, ratio)
	var blobName string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT b.name FROM blob b JOIN blob_replica r USING(content_hash)
 WHERE b.content_hash=decode($1,'hex') AND b.committed AND r.target='fixture' AND r.state='present'`, hash).Scan(&blobName))
	require.Equal(t, body.Bytes(), f.storedObject(t, blobName))
	var correct bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM file)=2
 AND NOT EXISTS(SELECT FROM file WHERE owner_entity_id=$1)
 AND EXISTS(SELECT FROM file f JOIN entity_marker m ON m.entity_id=f.created_by
 WHERE f.id=$2 AND m.name='legacy-unrecorded-creator'
 AND (f.content_metadata->>'imageAspectRatio')::numeric=1
 AND f.content_metadata @> '{"imageWidth":12,"imageHeight":6,"format":"image/png","format_version":1}')`, f.importedSpaceID(t, f.spaces[2]), id).Scan(&correct))
	require.True(t, correct)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM file f
 WHERE f.owner_entity_id=$1 AND f.mime='image/svg+xml' AND f.content_metadata @> '{"imageWidth":12,"imageHeight":6,"format":"image/svg+xml"}')`, f.importedSpaceID(t, f.spaces[4])).Scan(&correct))
	require.True(t, correct)
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Contains(t, report.Counts["import_created_file/picture"].AlteredIDs, id)
	require.Len(t, report.Counts["import_created_file/picture"].AlteredIDs, 2)
	require.Equal(t, []uuid.UUID{failure}, report.Counts["file_source_loss/fetch_failed/visuals"].SkippedIDs)
	require.Equal(t, []uuid.UUID{invalid}, report.Counts["file_source_loss/invalid_picture/visuals"].SkippedIDs)
	require.NotContains(t, report.Counts["file_source_loss/fetch_failed/visuals"].SkippedIDs, success)
}

// A fetched picture uses its owner's bucket and keeps its source visual name.
// Every room owns its bucket.
func TestImporterFetchedPicturesUseCanonicalBucketAndVisualName(t *testing.T) {
	f := newImportFixture(t, "Room owner", "Room member")
	var body bytes.Buffer
	require.NoError(t, png.Encode(&body, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body.Bytes()) }))
	defer server.Close()
	messaging, conversation, room := uuid.New(), uuid.New(), uuid.New()
	namelessConversation, namelessRoom := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO messaging(id,version) VALUES($1,1); UPDATE platform SET "messagingId"=$1;
 INSERT INTO room(id,version,"messagesCount",type,"displayName","avatarUrl")
 VALUES($2,1,0,'conversation_group','Group',$6),($8,1,0,'conversation_group','',$9);
 INSERT INTO conversation(id,version,"roomId","messagingId") VALUES($3,1,$2,$1),($7,1,$8,$1);
 INSERT INTO conversation_membership("conversationId","actorId") VALUES($3,$4),($3,$5),($7,$4),($7,$5)`,
		messaging, room, conversation, f.users[0].ID, f.users[1].ID, server.URL+"/room-avatar",
		namelessConversation, namelessRoom, server.URL+"/nameless-room-avatar")
	gallery, galleryID, visual := f.framedCallout(t, f.spaces[0], "media_gallery"), uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO media_gallery(id,version) VALUES($1,1);
 UPDATE callout_framing SET "mediaGalleryId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$2);
 INSERT INTO visual(id,version,name,uri,"mediaGalleryId","minWidth","maxWidth","minHeight","maxHeight","aspectRatio","allowedTypes","sortOrder","createdDate")
 VALUES($3,1,'mediaGalleryImage',$4,$1,0,1000,0,1000,1,'image/png',0,'2013-04-05T06:07:08Z')`, galleryID, gallery, visual, server.URL+"/gallery-image")
	f.fileVisual(t, f.spaces[1], "bannerWide", server.URL+"/banner-wide", nil)
	f.bindDSNs(t)
	command := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output, "--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- built importer and private fixture paths
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	var bannerName string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT f.name FROM profile p JOIN file f ON f.id=p.banner_wide_file_id
 AND f.owner_entity_id=p.entity_id WHERE p.entity_id=$1`,
		f.importedSpaceID(t, f.spaces[1])).Scan(&bannerName))
	require.Equal(t, "bannerWide", bannerName, "the fetched file keeps the raw visual name")
	var inBucket, hasLocator bool
	var name string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT f.bucket_id=p.entity_id AND f.bucket_id=entity_bucket(p.entity_id),f.name,
 EXISTS(SELECT FROM link l WHERE l.owner_entity_id=p.entity_id AND l.file_id=p.avatar_file_id
  AND l.role=link_protocol_role('mxc_avatar') AND l.uri='mxc://core/'||l.id)
 FROM profile p JOIN file f ON f.id=p.avatar_file_id AND f.owner_entity_id=p.entity_id
 WHERE p.entity_id=$1`, room).Scan(&inBucket, &name, &hasLocator))
	require.True(t, inBucket, "a room avatar is stored in the room's canonical bucket")
	require.Equal(t, "avatar", name)
	require.True(t, hasLocator, "the legacy named room gets a locator for its current profile slot")
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT f.name FROM gallery_item g JOIN file f ON f.id=g.file_id
 AND f.owner_entity_id=g.owner_entity_id WHERE g.owner_entity_id=$1`, gallery).Scan(&name))
	require.Equal(t, "mediaGalleryImage", name, "a gallery picture keeps its source visual name")
	var skipped bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM room WHERE id=$1)
 AND EXISTS(SELECT FROM storage_bucket WHERE entity_id=$1 AND cardinality(allowed_mime)=39 AND max_file_size=52428800)
 AND NOT EXISTS(SELECT FROM profile WHERE entity_id=$1) AND NOT EXISTS(SELECT FROM file WHERE owner_entity_id=$1)`, namelessRoom).Scan(&skipped))
	require.True(t, skipped)
	var report struct{ Counts actors.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 1, report.Counts["FIL04/nameless_room_avatar"].Skipped)
	require.EqualValues(t, 1, report.Counts["mxc_avatar/room"].Written)
}
