//go:build vips

package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestRequestUploadThenPublishANormalizedImage is the stack witness: requestUpload over the served GraphQL path signs the
// token, the PUT to the mounted file container normalizes an oriented HEIC with libvips, and the real publication transaction
// records the file as an upright JPEG with its upright dimensions, the bytes on the target under the blob's persisted name.
func TestRequestUploadThenPublishANormalizedImage(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	storageRoot := t.TempDir()
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	base, _ := startFileContainer(t, pool, storageRoot)
	input, err := os.ReadFile("../../internal/adapter/imaging/testdata/heic-orientation-6.heic")
	require.NoError(t, err)
	original, err := vips.NewImageFromBuffer(input)
	require.NoError(t, err)
	require.NoError(t, original.AutoRotate())
	width, height := original.Width(), original.Height()
	original.Close()

	uploads := &app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 24}
	served := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{Upload: uploads}}, Directives: resolver.Directives()}), false, false)
	body, err := json.Marshal(map[string]any{"query": `mutation($owner:UUID!,$size:Long!){requestUpload(owner:$owner,mime:"image/heic",size:$size,action:"CREATE_AND_ATTACH",destination:"attachment"){token url}}`,
		"variables": map[string]any{"owner": owner, "size": len(input)}})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	served.ServeHTTP(response, request.WithContext(app.WithActor(request.Context(), app.ActorContext{Requester: owner, Effective: owner})))
	var result struct {
		Data struct {
			RequestUpload struct{ Token, URL string }
		}
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	require.Empty(t, result.Errors, response.Body.String())

	created := putNamedFile(t, base+result.Data.RequestUpload.URL, result.Data.RequestUpload.Token, "image/heic", `attachment; filename="photo.heic"`, input)
	require.Equal(t, http.StatusCreated, created.status, created.body)
	require.Equal(t, "image/jpeg", created.body["mime"])
	var mime, name string
	var size int64
	var metadata map[string]any
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT f.mime,f.size,f.content_metadata,b.name FROM file f JOIN blob b ON b.content_hash=f.content_hash
 WHERE f.id=$1 AND f.bucket_id=$2 AND f.created_by=$2 AND b.committed`, created.body["id"], owner).Scan(&mime, &size, &metadata, &name))
	require.Equal(t, "image/jpeg", mime)
	require.EqualValues(t, created.body["size"], size)
	require.Equal(t, map[string]any{"format": "image/jpeg", "format_version": float64(1), "imageWidth": float64(width),
		"imageHeight": float64(height)}, metadata)
	stored, err := os.Open(filepath.Join(storageRoot, storage.BlobPath(name))) //nolint:gosec // the test's own storage root
	require.NoError(t, err)
	decoded, err := jpeg.DecodeConfig(stored)
	require.NoError(t, stored.Close())
	require.NoError(t, err)
	require.Equal(t, []int{width, height}, []int{decoded.Width, decoded.Height}, "the published bytes are the upright JPEG")
}

func TestRequestUploadThenPublishANormalizedImageInEveryVisualSlot(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	base, _ := startFileContainer(t, pool, t.TempDir())
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	uploads := &app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}
	_, err := pool.Exec(ctx, `UPDATE entity_type_config SET options=jsonb_set(options,'{visual_constraints}',(
 SELECT jsonb_agg(jsonb_build_object(
  'name',c,'minWidth',32,'maxWidth',128,'minHeight',32,'maxHeight',128,
  'minAspectRatio',0.5,'maxAspectRatio',2,'allowedTypes',jsonb_build_array('image/png')
 )) FROM unnest(ARRAY['avatar','banner','banner_wide','card','media_gallery_image']) c
 )) WHERE entity_type='platform'`)
	require.NoError(t, err)
	picture := func(width int) []byte {
		t.Helper()
		var body bytes.Buffer
		require.NoError(t, png.Encode(&body, image.NewNRGBA(image.Rect(0, 0, width, width))))
		return body.Bytes()
	}
	alt, ratio, order := "A grant image", 1.0, 7
	good, bad := picture(64), picture(8)
	mint := func(t *testing.T, slot string, content []byte) (app.UploadAuthorizationToken, uuid.UUID) {
		t.Helper()
		destination := app.UploadDestination{Slot: slot, DisplayName: "Grant image", Alt: &alt, AspectRatio: &ratio}
		if slot == "gallery" {
			destination.SortOrder = &order
		}
		grant, err := uploads.Request(ctx, app.UploadRequest{Owner: owner, MIME: "image/png",
			Size: int64(len(content)), Action: app.UploadCreateAndAttach, Destination: &destination})
		require.NoError(t, err)
		claims, err := signer.VerifyUpload(ctx, grant.Token, time.Now())
		require.NoError(t, err)
		require.Equal(t, &alt, claims.Destination.Alt)
		require.Equal(t, &ratio, claims.Destination.AspectRatio)
		require.Equal(t, destination.SortOrder, claims.Destination.SortOrder)
		return grant, claims.FileID
	}
	invalid, invalidID := mint(t, "avatar", bad)
	refused := putFile(t, base+invalid.URL, invalid.Token, "image/png", bad)
	require.Equal(t, http.StatusBadRequest, refused.status, refused.body)
	var rows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE id=$1`, invalidID).Scan(&rows))
	require.Zero(t, rows)

	for _, slot := range []string{"avatar", "banner", "banner_wide", "card", "gallery"} {
		t.Run(slot, func(t *testing.T) {
			grant, id := mint(t, slot, good)
			created := putFile(t, base+grant.URL, grant.Token, "image/png", good)
			require.Equal(t, http.StatusCreated, created.status, created.body)
			require.Equal(t, id.String(), created.body["id"])
			var state, savedAlt string
			var shape float64
			require.NoError(t, pool.QueryRow(ctx, `SELECT f.attachment_state, a.alt,
 COALESCE(a.aspect_ratio,(f.content_metadata->>'imageAspectRatio')::float8)
 FROM file f JOIN profile p ON p.entity_id=f.owner_entity_id
 CROSS JOIN LATERAL (
  SELECT v.alt,v.aspect_ratio FROM (VALUES
   ('avatar',p.avatar_file_id,p.avatar_alt,NULL::float8),('banner',p.banner_file_id,p.banner_alt,NULL::float8),
   ('banner_wide',p.banner_wide_file_id,p.banner_wide_alt,NULL::float8),('card',p.card_file_id,p.card_alt,NULL::float8)
  ) AS v(slot,file_id,alt,aspect_ratio) WHERE v.slot=$3 AND v.file_id=f.id
  UNION ALL
  SELECT g.alt,g.aspect_ratio FROM gallery_item g WHERE $3='gallery' AND g.owner_entity_id=p.entity_id AND g.file_id=f.id
   AND g.display_name='Grant image' AND g.sort_order=7
 ) a WHERE f.id=$1 AND f.owner_entity_id=$2 AND f.created_by=$2`, id, owner, slot).Scan(&state, &savedAlt, &shape))
			require.Equal(t, "attached", state)
			require.Equal(t, alt, savedAlt)
			require.Equal(t, ratio, shape)
		})
	}
	var oldAvatar uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT avatar_file_id FROM profile WHERE entity_id=$1`, owner).Scan(&oldAvatar))
	var grants [2]visualGrantAttempt
	for i := range grants {
		content := picture(64 + i)
		grant, id := mint(t, "avatar", content)
		grants[i] = visualGrantAttempt{grant: grant, id: id, content: content}
	}
	concurrentVisualGrants(t, pool, owner, base, oldAvatar, grants)

	var previousCard uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT card_file_id FROM profile WHERE entity_id=$1`, owner).Scan(&previousCard))
	fault, faultID := mint(t, "card", good)
	_, err = pool.Exec(ctx, `ALTER TABLE profile RENAME COLUMN card_alt TO unavailable_alt`)
	require.NoError(t, err)
	refused = putFile(t, base+fault.URL, fault.Token, "image/png", good)
	require.Equal(t, http.StatusInternalServerError, refused.status, refused.body)
	_, err = pool.Exec(ctx, `ALTER TABLE profile RENAME COLUMN unavailable_alt TO card_alt`)
	require.NoError(t, err)
	var card uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT card_file_id FROM profile WHERE entity_id=$1`, owner).Scan(&card))
	require.Equal(t, previousCard, card)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE id=$1`, faultID).Scan(&rows))
	require.Zero(t, rows, "a failed slot write cannot publish the file")

	missing, missingID := mint(t, "avatar", good)
	_, err = pool.Exec(ctx, `DELETE FROM profile WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	refused = putFile(t, base+missing.URL, missing.Token, "image/png", good)
	require.Equal(t, http.StatusNotFound, refused.status, refused.body)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE id=$1`, missingID).Scan(&rows))
	require.Zero(t, rows, "a failed attachment rolls the file row back")
}

type visualGrantAttempt struct {
	grant   app.UploadAuthorizationToken
	id      uuid.UUID
	content []byte
}

func concurrentVisualGrants(t *testing.T, pool *pgxpool.Pool, owner uuid.UUID, base string, previous uuid.UUID, grants [2]visualGrantAttempt) {
	t.Helper()
	ctx := t.Context()
	blocking, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = blocking.Rollback(ctx) }()
	// Hold the fixture row until both requests have reached their profile UPDATE. Each uses a
	// different blob, so neither is waiting on the other grant's blob publication.
	_, err = blocking.Exec(ctx, `UPDATE profile SET avatar_alt=avatar_alt WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	replies := make(chan uploadReply, len(grants))
	for _, attempt := range grants {
		go func() {
			var reply uploadReply
			defer func() { replies <- reply }()
			reply = putFile(t, base+attempt.grant.URL, attempt.grant.Token, "image/png", attempt.content)
		}()
	}
	waiting := func() bool {
		var count int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%name: SetProfileSlotFile%'`).Scan(&count)
		return err == nil && count == len(grants)
	}
	require.Eventually(t, waiting, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, blocking.Commit(ctx))
	for range grants {
		reply := <-replies
		require.Equal(t, http.StatusCreated, reply.status, reply.body)
	}
	var current uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT avatar_file_id FROM profile WHERE entity_id=$1`, owner).Scan(&current))
	require.Contains(t, []uuid.UUID{grants[0].id, grants[1].id}, current)
	var referenced []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT ARRAY(SELECT id FROM file WHERE owner_entity_id=$1 AND id=ANY($2::uuid[]))`,
		owner, []uuid.UUID{previous, grants[0].id, grants[1].id}).Scan(&referenced))
	require.Equal(t, []uuid.UUID{current}, referenced, "only the file currently in the slot keeps its reference")
}
