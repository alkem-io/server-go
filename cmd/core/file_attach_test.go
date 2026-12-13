package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// fileFixture is core's composition serving GraphQL (with its SQL statistics) over a private space with an administrator, a
// member and an outsider, and a gallery post in the space.
type fileFixture struct {
	pool                    *pgxpool.Pool
	served                  http.Handler
	faults                  *fileFaults
	admin, member, outsider uuid.UUID
	space, post             uuid.UUID
}

// fileFaults counts the served statements for the SQL statistics and cancels the one named statement, so a test sees what a
// failing statement leaves behind.
type fileFaults struct {
	postgres.SQLTracer
	fail        atomic.Pointer[string]
	sourceReads atomic.Int32
}

func (f *fileFaults) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = f.SQLTracer.TraceQueryStart(ctx, conn, data)
	if strings.HasPrefix(data.SQL, "-- name: ReadableFileSources ") {
		f.sourceReads.Add(1)
	}
	if name := f.fail.Load(); name != nil && strings.HasPrefix(data.SQL, "-- name: "+*name+" ") {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

type fileAnswer struct {
	Data       json.RawMessage
	Extensions struct{ SQLQueries, SQLControls int }
	Errors     []struct {
		Message    string
		Extensions struct{ Code string }
	}
}

func (a fileAnswer) codes() []string {
	codes := make([]string, 0, len(a.Errors))
	for _, e := range a.Errors {
		codes = append(codes, e.Extensions.Code)
	}
	return codes
}

func newFileFixture(t *testing.T, mount ...func(*app.Services, *postgres.Store)) *fileFixture {
	t.Helper()
	coreUploadKey(t)
	pool := testkit.RegistryDatabase(t)
	configuration := pool.Config().Copy()
	faults := &fileFaults{}
	configuration.ConnConfig.Tracer = faults
	serving, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(serving.Close)
	cfg := &config.Config{}
	cfg.Bootstrap.DefaultFlowStates = []string{"Backlog", "Done"}
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	cfg.Public.Boot.Storage.MaxFileSize = 1 << 20
	configureCoreNotificationFixture(t, cfg, "")
	store := postgres.NewStore(pgscope.New(serving), config.DefaultCorePolicy())
	services, err := buildSpacesServices(t.Context(), serving, store, cfg, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, services.bootstrap(t.Context(), store, cfg, zap.NewNop()))
	for _, configure := range mount {
		configure(services.Services, store)
	}
	f := &fileFixture{pool: pool, faults: faults, served: graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: cfg}, Directives: resolver.Directives()}), true, false)}
	users := make([]uuid.UUID, 3)
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for i := range users {
			name := "filer-" + uuid.NewString()
			if err := tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Fi','Ler','Fi Ler')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&users[i]); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Files','{"allow_subspaces":true,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "files-"+uuid.NewString(), users[0]).Scan(&f.space); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, users[1], f.space); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,'gallery-post','Gallery post',NULL,NULL,$2),'gallery' RETURNING id`,
			f.space, users[0]).Scan(&f.post)
	}))
	f.admin, f.member, f.outsider = users[0], users[1], users[2]
	return f
}

// upload plants what the file container's publication leaves: a committed blob and a never-attached file row in the bucket,
// with its measured image when width and height are given.
func (f *fileFixture) upload(t *testing.T, bucket, creator uuid.UUID, mime string, width, height int) uuid.UUID {
	t.Helper()
	file := uuid.New()
	hash := sha256.Sum256([]byte(file.String()))
	metadata := map[string]any{"format": mime, "format_version": 1}
	if width > 0 {
		metadata["imageWidth"], metadata["imageHeight"] = width, height
	}
	encoded, err := json.Marshal(metadata)
	require.NoError(t, err)
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, hash[:], fmt.Sprintf("%x", hash)); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 VALUES($1,$2,$3,$4,1,$5,$6,$7)`, file, bucket, hash[:], mime, "upload-"+file.String(), encoded, creator)
		return err
	}))
	return file
}

func (f *fileFixture) do(t *testing.T, actor uuid.UUID, query string, variables map[string]any) fileAnswer {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.served.ServeHTTP(response, request.WithContext(app.WithActor(request.Context(), app.ActorContext{Requester: actor, Effective: actor})))
	var answer fileAnswer
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
	return answer
}

const attachFileDocument = `mutation($owner:UUID!,$file:UUID!,$destination:String!,$name:String!,$sort:Int,$alt:String,$ratio:Float){
 attachFile(owner:$owner,file:$file,destination:$destination,displayName:$name,sortOrder:$sort,alt:$alt,aspectRatio:$ratio){id}}`

// spaceImagesDocument reads the space's images as the client's space shell does (avatar and banner, the banner's ratio).
const spaceImagesDocument = `query($id:UUID!){node(id:$id){... on Space{about{facets{namespace name value}}}}}`

const detachFileDocument = `mutation($owner:UUID!,$file:UUID!,$destination:String!){detachFile(owner:$owner,file:$file,destination:$destination){id}}`

func TestAttachInlineImageCopiesReadableSourceForDocument(t *testing.T) {
	unsetDocumentOpen(t)
	f := newFileFixture(t)
	doc := f.do(t, f.admin, `mutation($input:CreateDocumentInput!){createDocument(input:$input){node{id}}}`,
		map[string]any{"input": map[string]any{"parent": f.space, "docType": "RICHTEXT", "displayName": "Memo"}})
	require.Empty(t, doc.Errors)
	var created struct {
		CreateDocument struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(doc.Data, &created))
	owner := created.CreateDocument.Node.ID
	const mutation = `mutation($owner:UUID!,$file:UUID!){attachInlineImage(owner:$owner,file:$file)}`
	source := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.admin, f.space, source, "avatar", nil))
	hidden := f.upload(t, f.space, f.outsider, "image/png", 400, 400)
	require.Equal(t, []string{"NOT_FOUND"}, f.do(t, f.admin, mutation, map[string]any{"owner": owner, "file": hidden}).codes())
	answer := f.do(t, f.admin, mutation, map[string]any{"owner": owner, "file": source})
	require.Empty(t, answer.Errors)
	var admitted struct{ AttachInlineImage uuid.UUID }
	require.NoError(t, json.Unmarshal(answer.Data, &admitted))
	copyID := admitted.AttachInlineImage
	require.NotEqual(t, source, copyID)
	present, by := f.ownerRow(t, owner, copyID)
	require.True(t, present)
	require.Equal(t, f.admin, *by)
	present, _ = f.ownerRow(t, owner, source)
	require.False(t, present)
	var sameBlob bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT f.bucket_id=entity_bucket($1) AND f.content_hash=s.content_hash
 FROM file f CROSS JOIN file s WHERE f.id=$2 AND s.id=$3`, owner, copyID, source).Scan(&sameBlob))
	require.True(t, sameBlob)
	answer = f.do(t, f.admin, mutation, map[string]any{"owner": owner, "file": copyID})
	require.Empty(t, answer.Errors)
	require.NoError(t, json.Unmarshal(answer.Data, &admitted))
	require.Equal(t, copyID, admitted.AttachInlineImage)
}

func (f *fileFixture) attach(t *testing.T, actor, owner, file uuid.UUID, destination string, extra map[string]any) []string {
	t.Helper()
	variables := map[string]any{"owner": owner, "file": file, "destination": destination, "name": "Shown " + destination}
	for key, value := range extra {
		variables[key] = value
	}
	answer := f.do(t, actor, attachFileDocument, variables)
	if len(answer.Errors) == 0 {
		var data struct{ AttachFile struct{ ID uuid.UUID } }
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		require.Equal(t, owner, data.AttachFile.ID, "the owner answers as node(id)")
	}
	return answer.codes()
}

func (f *fileFixture) detach(t *testing.T, actor, owner, file uuid.UUID, destination string) []string {
	t.Helper()
	return f.do(t, actor, detachFileDocument, map[string]any{"owner": owner, "file": file, "destination": destination}).codes()
}

// ownerRow reads the file's owner as the file read permission reads it: whether owner owns the file, and the file's creator.
func (f *fileFixture) ownerRow(t *testing.T, owner, file uuid.UUID) (bool, *uuid.UUID) {
	t.Helper()
	var by *uuid.UUID
	err := f.pool.QueryRow(t.Context(), `SELECT created_by FROM file WHERE id=$2 AND owner_entity_id=$1`, owner, file).Scan(&by)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	require.NoError(t, err)
	return true, by
}

// released reports an uploaded file's row gone with its blob kept.
func (f *fileFixture) released(t *testing.T, file uuid.UUID) bool {
	t.Helper()
	hash := sha256.Sum256([]byte(file.String()))
	var released bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM file WHERE id=$1)
 AND EXISTS(SELECT FROM blob WHERE content_hash=$2 AND committed)`, file, hash[:]).Scan(&released))
	return released
}

func (f *fileFixture) attachment(t *testing.T, file uuid.UUID) string {
	t.Helper()
	var state string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT attachment_state FROM file WHERE id=$1`, file).Scan(&state))
	return state
}

// TestAttachFileWritesTheSlotAndTheOwnerRow is a witness over core's served GraphQL:
// a space administrator sets the avatar and banner from their own uploads and replaces the avatar, each
// write naming the file in the profile slot and as the file's owner in one transaction and recording the attachment; the ratio is
// the image's or the given one within the slot's range. A member without UPDATE, an unreadable file or an out-of-range ratio
// is refused. Replacing or detaching the last use removes the file row and keeps its blob.
func TestAttachFileWritesTheSlotAndTheOwnerRow(t *testing.T) {
	f := newFileFixture(t)
	avatar := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Equal(t, []string{"FORBIDDEN"}, f.attach(t, f.member, f.space, avatar, "avatar", nil), "changing an image needs UPDATE on its owner")
	require.Equal(t, []string{"NOT_FOUND"}, f.attach(t, f.outsider, f.space, avatar, "avatar", nil), "an owner the caller cannot read is absent")
	require.Equal(t, "never", f.attachment(t, avatar))
	require.Empty(t, f.attach(t, f.admin, f.space, avatar, "avatar", map[string]any{"alt": "Our logo"}))
	present, by := f.ownerRow(t, f.space, avatar)
	require.True(t, present)
	require.Equal(t, f.admin, *by)
	require.Equal(t, "attached", f.attachment(t, avatar))

	banner := f.upload(t, f.space, f.admin, "image/png", 1200, 150)
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, f.space, banner, "banner", map[string]any{"ratio": 3}), "a ratio outside the slot's range")
	require.Empty(t, f.attach(t, f.admin, f.space, banner, "banner", map[string]any{"ratio": 7}))
	type facet struct {
		Namespace, Name string
		Value           json.RawMessage
	}
	readImage := func(answer fileAnswer, slot string) *struct {
		ID          uuid.UUID `json:"file_id"`
		Alt         *string   `json:"alt"`
		AspectRatio *float64  `json:"aspect_ratio"`
	} {
		t.Helper()
		var read struct {
			Node struct{ About struct{ Facets []facet } }
		}
		require.Empty(t, answer.Errors)
		require.NoError(t, json.Unmarshal(answer.Data, &read))
		for _, f := range read.Node.About.Facets {
			if f.Namespace == "profile" && f.Name == slot {
				var image struct {
					ID          uuid.UUID `json:"file_id"`
					Alt         *string   `json:"alt"`
					AspectRatio *float64  `json:"aspect_ratio"`
				}
				require.NoError(t, json.Unmarshal(f.Value, &image))
				return &image
			}
		}
		t.Fatalf("missing image slot %q", slot)
		return nil
	}
	answer := f.do(t, f.member, spaceImagesDocument, map[string]any{"id": f.space})
	avatarFace := readImage(answer, "avatar")
	require.Equal(t, avatar, avatarFace.ID)
	require.Equal(t, "Our logo", *avatarFace.Alt)

	var ratio float64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (content_metadata->>'imageAspectRatio')::float8 FROM file WHERE id=$1`, avatar).Scan(&ratio))
	require.InDelta(t, 1.0, ratio, 1e-9, "taken from the image when absent")
	require.InDelta(t, 7.0, *readImage(answer, "banner").AspectRatio, 1e-9, "the given ratio within 6..10")
	require.Empty(t, f.attach(t, f.admin, f.space, banner, "banner", nil), "attaching the same file again is an in-place update")
	answer = f.do(t, f.member, spaceImagesDocument, map[string]any{"id": f.space})
	bannerFace := readImage(answer, "banner")
	require.InDelta(t, 8.0, *bannerFace.AspectRatio, 1e-9, "absent again, the image's ratio")
	require.Nil(t, bannerFace.Alt)

	replacement := f.upload(t, f.space, f.admin, "image/png", 300, 300)
	require.Empty(t, f.attach(t, f.admin, f.space, replacement, "avatar", nil))
	require.True(t, f.released(t, avatar), "the replaced avatar's row goes with its owner's last use")
	present, _ = f.ownerRow(t, f.space, replacement)
	require.True(t, present)

	staged := f.upload(t, f.space, f.member, "image/png", 300, 300)
	require.Equal(t, []string{"NOT_FOUND"}, f.attach(t, f.admin, f.space, staged, "card", nil), "another's unattached upload is not readable")
	var claimed bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT owner_entity_id IS NOT NULL OR EXISTS(SELECT FROM file c
 WHERE c.content_hash=f.content_hash AND c.id<>f.id) FROM file f WHERE f.id=$1`, staged).Scan(&claimed))
	require.False(t, claimed, "nobody claims or copies another's ownerless upload")
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, f.space, replacement, "avatar", map[string]any{"sort": 1}), "a slot has no order")
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, f.space, replacement, "poster", nil), "an undeclared destination")
	wide := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, f.space, wide, "banner_wide", nil), "an image outside the slot's size")
	pdf := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, f.space, pdf, "card", nil), "a type the slot does not allow")

	require.Equal(t, []string{"FORBIDDEN"}, f.detach(t, f.member, f.space, replacement, "avatar"))
	require.Empty(t, f.detach(t, f.admin, f.space, replacement, "avatar"))
	require.True(t, f.released(t, replacement), "detaching the last use removes the file row")
	var slot *uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT avatar_file_id FROM profile WHERE entity_id=$1`, f.space).Scan(&slot))
	require.Nil(t, slot)
	require.Equal(t, []string{"NOT_FOUND"}, f.detach(t, f.admin, f.space, replacement, "avatar"), "an occurrence that is not there")
}

func TestAttachFileGivesEachNewUseItsOwnID(t *testing.T) {
	f := newFileFixture(t)
	imageFile := f.upload(t, f.space, f.admin, "image/png", 400, 250)
	require.Empty(t, f.attach(t, f.admin, f.space, imageFile, "avatar", map[string]any{"ratio": 1.0}))
	_, err := f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=(SELECT sum(size) FROM file WHERE bucket_id=$1) WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, f.space, imageFile, "card", nil))
	var card *uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT card_file_id FROM profile WHERE entity_id=$1`, f.space).Scan(&card))
	require.Nil(t, card)
	var files int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=(SELECT content_hash FROM file WHERE id=$1)`, imageFile).Scan(&files))
	require.Equal(t, 1, files, "quota refusal rolls back the new use")
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=quota_bytes+1 WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	require.Empty(t, f.attach(t, f.admin, f.space, imageFile, "card", nil))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT card_file_id FROM profile WHERE entity_id=$1`, f.space).Scan(&card))
	require.NotNil(t, card)
	require.NotEqual(t, imageFile, *card)
	require.Empty(t, f.attach(t, f.admin, f.space, *card, "card", nil), "saving the same use at a full quota succeeds")
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	failQuery := "OwnerNamedFileUses"
	f.faults.fail.Store(&failQuery)
	failed := f.attach(t, f.admin, f.space, imageFile, "attachment", nil)
	f.faults.fail.Store(nil)
	require.NotEmpty(t, failed)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=(SELECT content_hash FROM file WHERE id=$1)`, imageFile).Scan(&files))
	require.Equal(t, 2, files, "a failed carrier check leaves the existing uses intact")
	require.Empty(t, f.attach(t, f.admin, f.space, imageFile, "attachment", nil))
	var plain uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM file WHERE owner_entity_id=$1 AND id<>ALL($2)`,
		f.space, []uuid.UUID{imageFile, *card}).Scan(&plain))
	require.Empty(t, f.attach(t, f.admin, f.space, plain, "attachment", nil))
	require.Empty(t, f.attach(t, f.admin, f.post, imageFile, "gallery", nil))
	var gallery uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT file_id FROM gallery_item WHERE owner_entity_id=$1`, f.post).Scan(&gallery))
	require.NotContains(t, []uuid.UUID{imageFile, *card, plain}, gallery)
	require.Empty(t, f.attach(t, f.admin, f.post, imageFile, "gallery", nil), "an identical request naming the original source adds another use")
	var nextGallery uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT file_id FROM gallery_item WHERE owner_entity_id=$1 AND file_id<>$2`, f.post, gallery).Scan(&nextGallery))
	require.NotContains(t, []uuid.UUID{imageFile, *card, plain, gallery}, nextGallery)
	require.Empty(t, f.attach(t, f.admin, f.post, gallery, "gallery", nil))
	uses := []uuid.UUID{imageFile, *card, plain, gallery, nextGallery}
	var shared, rows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(DISTINCT content_hash),count(*) FROM file WHERE id=ANY($1)`, uses).Scan(&shared, &rows))
	require.Equal(t, []int{1, 5}, []int{shared, rows})
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=(SELECT content_hash FROM file WHERE id=$1)`, imageFile).Scan(&files))
	require.Equal(t, 5, files, "an update naming the saved gallery file inserts no row")

	root := t.TempDir()
	_, err = f.pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('uses','fs',$1)`, root)
	require.NoError(t, err)
	target, err := storage.OpenLocal(t.Context(), root)
	require.NoError(t, err)
	staging, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	ingest := &app.FileIngestService{Contents: store, Staging: staging, Targets: map[string]app.BlobStorage{"uses": target}}
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewGray(image.Rect(0, 0, 400, 250))))
	newHash := sha256.Sum256(data.Bytes())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	changed, err := ingest.ReplaceTrustedContent(ctx, *card, &data)
	require.NoError(t, err)
	require.Equal(t, *card, changed.ID)
	var originalUses, changedUses int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE content_hash=$2), count(*) FILTER (WHERE content_hash=$3)
 FROM file WHERE id=ANY($1)`, uses, f.fileHash(t, imageFile), newHash[:]).Scan(&originalUses, &changedUses))
	require.Equal(t, []int{4, 1}, []int{originalUses, changedUses}, "saving the card changes only the card's bytes")
}

func (f *fileFixture) fileHash(t *testing.T, id uuid.UUID) []byte {
	t.Helper()
	var hash []byte
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT content_hash FROM file WHERE id=$1`, id).Scan(&hash))
	return hash
}

func TestConcurrentAttachmentsReleaseTheFileActuallyDisplaced(t *testing.T) {
	f := newFileFixture(t)
	original := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.admin, f.space, original, "avatar", nil))
	candidates := []uuid.UUID{
		original,
		f.upload(t, f.space, f.admin, "image/png", 400, 400),
		f.upload(t, f.space, f.admin, "image/png", 400, 400),
	}
	next := candidates[1:]
	ctx := t.Context()
	held, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = held.Rollback(ctx) }()
	_, err = held.Exec(ctx, `UPDATE profile SET avatar_alt=avatar_alt WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	results := make(chan []string, len(next))
	for _, file := range next {
		go func() {
			var codes []string
			defer func() { results <- codes }()
			codes = f.attach(t, f.admin, f.space, file, "avatar", nil)
		}()
	}
	require.Eventually(t, func() bool {
		var waiting int
		err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%name: SetProfileSlotFile%'`).Scan(&waiting)
		return err == nil && waiting == len(next)
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, held.Commit(ctx))
	for range next {
		require.Empty(t, <-results)
	}
	var winner uuid.UUID
	var referenced []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT avatar_file_id,ARRAY(SELECT id FROM file WHERE owner_entity_id=$1 AND id=ANY($2))
 FROM profile WHERE entity_id=$1`, f.space, candidates).Scan(&winner, &referenced))
	require.Contains(t, next, winner)
	require.Equal(t, []uuid.UUID{winner}, referenced)
}

func TestRemovingASharedSlotKeepsAnImportedInlineUseReadable(t *testing.T) {
	f := newFileFixture(t)
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	router := chi.NewRouter()
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: store}, func(next http.Handler) http.Handler { return next })
	for _, action := range []string{"replace", "detach", "detach-with-link-description"} {
		t.Run(action, func(t *testing.T) {
			old := f.upload(t, f.space, f.admin, "image/png", 400, 400)
			check := func() int {
				body, err := json.Marshal(app.FileAuthzCheckRequest{File: old, Actor: &f.member})
				require.NoError(t, err)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/authz/file", bytes.NewReader(body)))
				return response.Code
			}
			require.Equal(t, http.StatusForbidden, check(), "the member did not upload this file")
			require.Empty(t, f.attach(t, f.admin, f.space, old, "avatar", nil))
			description := "![Imported](/api/files/" + old.String() + ")"
			readText := `SELECT description FROM profile WHERE entity_id=$1`
			if action == "detach-with-link-description" {
				_, err := f.pool.Exec(t.Context(), `INSERT INTO link(owner_entity_id,role,uri,description,created_by)
 SELECT $1,a.id,'https://example.test/', $3,$2 FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='website'`,
					f.space, f.admin, description)
				require.NoError(t, err)
				readText = `SELECT description FROM link WHERE owner_entity_id=$1 AND uri='https://example.test/'`
			} else {
				_, err := f.pool.Exec(t.Context(), `UPDATE profile SET description=$2 WHERE entity_id=$1`, f.space, description)
				require.NoError(t, err)
				require.Empty(t, saveFileUseSpaceDescription(t, f, description).Errors)
			}
			require.Equal(t, http.StatusOK, check())
			if action == "replace" {
				another := f.upload(t, f.space, f.admin, "image/png", 400, 400)
				require.Empty(t, f.attach(t, f.admin, f.space, another, "avatar", nil))
			} else {
				require.Empty(t, f.detach(t, f.admin, f.space, old, "avatar"))
			}
			var saved string
			require.NoError(t, f.pool.QueryRow(t.Context(), readText, f.space).Scan(&saved))
			require.Equal(t, description, saved)
			require.Equal(t, http.StatusOK, check(), "the derived inline reference still admits the member's read")
		})
	}
}

func TestRemovingASharedLinkKeepsAnImportedInlineUseReadable(t *testing.T) {
	f := newFileFixture(t)
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	router := chi.NewRouter()
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: store}, func(next http.Handler) http.Handler { return next })
	for _, action := range []string{"delete", "change"} {
		t.Run(action, func(t *testing.T) {
			file := f.upload(t, f.space, f.admin, "image/png", 400, 400)
			description := "[Imported image](/api/files/" + file.String() + ")"
			_, err := f.pool.Exec(t.Context(), `UPDATE profile SET description=$2 WHERE entity_id=$1`, f.space, description)
			require.NoError(t, err)
			var link uuid.UUID
			require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(t.Context(), `UPDATE file SET attachment_state='attached' WHERE id=$1`, file); err != nil {
					return err
				}
				if _, err := tx.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.space, file); err != nil {
					return err
				}
				return tx.QueryRow(t.Context(), `INSERT INTO link(owner_entity_id,role,uri,file_id,created_by)
 SELECT $1,a.id,'https://example.test/old',$2,$3 FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='website' RETURNING id`,
					f.space, file, f.admin).Scan(&link)
			}))
			if action == "delete" {
				answer := f.do(t, f.admin, `mutation($id:UUID!){deleteLink(id:$id){id}}`, map[string]any{"id": link})
				require.Empty(t, answer.Errors)
			} else {
				answer := f.do(t, f.admin, `mutation($id:UUID!,$owner:UUID!){upsertLink(id:$id,owner:$owner,role:"website",uri:"https://example.test/new"){id}}`,
					map[string]any{"id": link, "owner": f.space})
				require.Empty(t, answer.Errors)
			}
			var uses int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM link WHERE id=$1 AND file_id=$2`, link, file).Scan(&uses))
			require.Zero(t, uses, "the direct carrier no longer names the file")
			body, err := json.Marshal(app.FileAuthzCheckRequest{File: file, Actor: &f.member})
			require.NoError(t, err)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/authz/file", bytes.NewReader(body)))
			require.Equal(t, http.StatusOK, response.Code, "the remaining About address admits the non-creator's read")
		})
	}
}

func saveFileUseSpaceDescription(t *testing.T, f *fileFixture, description string) fileAnswer {
	t.Helper()
	return f.do(t, f.admin, `mutation($id:UUID!,$text:String!){updateSpace(id:$id,about:{description:$text}){id}}`,
		map[string]any{"id": f.space, "text": description})
}

func TestTextUsesCopyAnOwnersSlotButKeepABareReference(t *testing.T) {
	f := newFileFixture(t)
	avatar := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.admin, f.space, avatar, "avatar", nil))
	attachment := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	require.Empty(t, f.attach(t, f.admin, f.space, attachment, "attachment", nil))
	url := func(id uuid.UUID) string { return "/api/files/" + id.String() }
	requested := url(avatar) + " " + url(attachment)
	statement := "OwnerTexts"
	f.faults.fail.Store(&statement)
	refused := saveFileUseSpaceDescription(t, f, requested)
	f.faults.fail.Store(nil)
	require.NotEmpty(t, refused.Errors)
	var uses int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1`, f.fileHash(t, avatar)).Scan(&uses))
	require.Equal(t, 1, uses, "a failed use lookup creates no file")
	require.Empty(t, saveFileUseSpaceDescription(t, f, requested).Errors)
	read := func() (string, uuid.UUID) {
		t.Helper()
		var description string
		var slot uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT description,avatar_file_id FROM profile WHERE entity_id=$1`, f.space).Scan(&description, &slot))
		return description, slot
	}
	saved, slot := read()
	links := strings.Fields(saved)
	require.Len(t, links, 2)
	require.NotEqual(t, url(avatar), links[0])
	require.Equal(t, url(attachment), links[1])
	require.Equal(t, avatar, slot)
	inline, err := uuid.Parse(strings.TrimPrefix(links[0], "/api/files/"))
	require.NoError(t, err)
	require.Equal(t, f.fileHash(t, avatar), f.fileHash(t, inline))
	require.Empty(t, saveFileUseSpaceDescription(t, f, saved).Errors)
	resaved, _ := read()
	require.Equal(t, saved, resaved)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1`, f.fileHash(t, avatar)).Scan(&uses))
	require.Equal(t, 2, uses)
}

func TestEscapedFacetTextRewritesOnlyItsCanonicalFileAddresses(t *testing.T) {
	f := newFileFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO attribute_type(namespace,name,kind,allowed_entity_types)
 VALUES ('fixture','file_text','section','{space}')`)
	require.NoError(t, err)
	source := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	locator := "/api/files/" + source.String()
	external := "https://files.example.net/p'" + locator
	value := "[outside](" + external + ") [caption](<" + locator + ">)\n" + locator
	answer := f.do(t, f.admin, `mutation($id:UUID!,$v:JSON!){updateSpace(id:$id,about:{facets:[{namespace:"fixture",name:"file_text",value:$v}]}){id}}`,
		map[string]any{"id": f.space, "v": value})
	require.Empty(t, answer.Errors)
	var saved string
	var copied uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT a.value#>>'{}',r.id FROM entity_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id JOIN file r ON r.owner_entity_id=a.entity_id
 WHERE a.entity_id=$1 AND t.namespace='fixture' AND t.name='file_text'`, f.space).Scan(&saved, &copied))
	require.NotEqual(t, source, copied)
	require.Equal(t, f.fileHash(t, source), f.fileHash(t, copied))
	copiedURL := "/api/files/" + copied.String()
	require.Equal(t, "[outside]("+external+") [caption](<"+copiedURL+">)\n"+copiedURL, saved)
}

func TestTextSavesLeaveExternalAndNonFilePathsAlone(t *testing.T) {
	f := newFileFixture(t, func(services *app.Services, store *postgres.Store) {
		services.Post = &app.PostService{Repository: store, Tx: store, Boot: services.Boot, Schemas: store.Schemas()}
	})
	source := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	locator := "/api/files/" + source.String()
	unreadable := f.upload(t, f.outsider, f.outsider, "application/pdf", 0, 0)
	description := "[off site](https://files.example.net" + locator + ") [different path](" + locator + "-preview)" +
		" [external path with a quote](https://files.example.net/p'" + locator + ")"
	_, err := f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=entity_bucket($1)`, f.post)
	require.NoError(t, err)
	got := f.do(t, f.admin, `mutation($id:UUID!,$body:String!){updatePost(id:$id,about:{description:$body}){node{id}}}`,
		map[string]any{"id": f.post, "body": description})
	require.Empty(t, got.Errors)
	refused := f.do(t, f.admin, `mutation($id:UUID!,$body:String!){updatePost(id:$id,about:{description:$body}){node{id}}}`,
		map[string]any{"id": f.post, "body": " [unreadable](/api/files/" + unreadable.String() + ")"})
	require.Len(t, refused.Errors, 1)
	require.Contains(t, refused.Errors[0].Message, unreadable.String())
	var saved string
	var files, refs int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT description,
 (SELECT count(*) FROM file WHERE content_hash IN (SELECT content_hash FROM file WHERE id IN ($2,$3))),
 (SELECT count(*) FROM file WHERE owner_entity_id=$1)
 FROM profile WHERE entity_id=$1`, f.post, source, unreadable).Scan(&saved, &files, &refs))
	require.Equal(t, description, saved)
	require.Equal(t, 2, files, "the unreadable source creates no copy")
	require.Zero(t, refs, "naming the source does not grant READ")
}

func TestInlineWritesKeepEachNewFileUse(t *testing.T) {
	unsetDocumentOpen(t)
	// Exercise the audited writer entry points without activating currently unmounted services in Core.
	f := newFileFixture(t, func(services *app.Services, store *postgres.Store) {
		guard := &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}
		services.Actor = &app.ActorService{Repo: store.Actors(), Guard: guard, Attributes: store}
		services.Post = &app.PostService{Repository: store, Tx: store, Boot: services.Boot, Schemas: store.Schemas()}
	})
	_, err := f.pool.Exec(t.Context(), `INSERT INTO attribute_type(namespace,name,kind,allowed_entity_types) VALUES
 ('fixture','file_facet','section','{user}'),('fixture','file_setting','setting','{user}')`)
	require.NoError(t, err)
	doc := f.do(t, f.admin, `mutation($input:CreateDocumentInput!){createDocument(input:$input){node{id}}}`,
		map[string]any{"input": map[string]any{"parent": f.space, "docType": "EXCALIDRAW", "displayName": "References"}})
	require.Empty(t, doc.Errors)
	var created struct {
		CreateDocument struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(doc.Data, &created))
	document := created.CreateDocument.Node.ID
	source := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	require.Empty(t, f.attach(t, f.admin, f.space, source, "attachment", nil))
	original := "/api/files/" + source.String()
	const profile = `SELECT COALESCE(description,'') FROM profile WHERE entity_id=$1`
	const attribute = `SELECT COALESCE((SELECT a.value#>>'{}' FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='fixture' AND t.name=$2),'')`
	for _, tc := range []struct {
		name, mutation, read string
		owner                uuid.UUID
		attribute, failQuery string
	}{
		{"post", `mutation($id:UUID!,$v:String!){updatePost(id:$id,about:{description:$v}){node{id}}}`, profile, f.post, "", "UpdatePostProfile"},
		{"document", `mutation($id:UUID!,$v:String!){updateDocument(id:$id,about:{description:$v}){id}}`, profile, document, "", "UpdateDocument"},
		{"actor", `mutation($id:UUID!,$v:String!){updateActor(id:$id,about:{description:$v}){id}}`, profile, f.admin, "", "CopyFiles"},
		{"attribute", `mutation($id:UUID!,$v:JSON!){updateActor(id:$id,about:{facets:[{namespace:"fixture",name:"file_facet",value:$v}]}){id}}`, attribute, f.admin, "file_facet", "UpsertEntityAttributes"},
		{"setting", `mutation($id:UUID!,$v:JSON!){setSettings(id:$id,namespace:"fixture",name:"file_setting",value:$v){id}}`, attribute, f.admin, "file_setting", "SetEntitySetting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func() string {
				args := []any{tc.owner}
				if tc.attribute != "" {
					args = append(args, tc.attribute)
				}
				var body string
				require.NoError(t, f.pool.QueryRow(t.Context(), tc.read, args...).Scan(&body))
				return body
			}
			save := func(body string) fileAnswer {
				return f.do(t, f.admin, tc.mutation, map[string]any{"id": tc.owner, "v": body})
			}
			before := read()
			_, err := f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=entity_bucket($1)`, tc.owner)
			require.NoError(t, err)
			require.Equal(t, []string{"VALIDATION"}, save(original).codes())
			require.Equal(t, before, read(), "a refused copy leaves the text unchanged")
			_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=entity_bucket($1)`, tc.owner)
			require.NoError(t, err)
			for _, statement := range []string{"ReadableFileSources", tc.failQuery} {
				f.faults.fail.Store(&statement)
				failure := save(original)
				f.faults.fail.Store(nil)
				require.NotEmpty(t, failure.Errors, "the write must fail when %s fails", statement)
				require.Equal(t, before, read(), "the failed write rolls back any new use")
			}
			answer := save(original)
			require.Empty(t, answer.Errors)
			owned := read()
			id, err := uuid.Parse(strings.TrimPrefix(owned, "/api/files/"))
			require.NoError(t, err)
			require.NotEqual(t, source, id)
			require.Equal(t, f.fileHash(t, source), f.fileHash(t, id))
			present, _ := f.ownerRow(t, tc.owner, id)
			require.True(t, present)
			require.Empty(t, save(owned).Errors)
			require.Equal(t, owned, read(), "saving an existing link keeps its ID")
		})
	}
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1`, f.fileHash(t, source)).Scan(&count))
	require.Equal(t, 6, count, "five uses made five rows, and re-saves made none")
}

func TestSpaceCreationCopiesEachDistinctTextSource(t *testing.T) {
	f := newFileFixture(t)
	source := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	second := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	address := "/api/files/" + source.String()
	secondAddress := "/api/files/" + second.String()
	blueprint := map[string]any{"v": 1, "root": "space", "nodes": []any{map[string]any{
		"key": "space", "parent": nil, "type": "space", "profile": map[string]any{
			"display_name": "Two independent files", "description": strings.Join([]string{address, secondAddress, address}, " "),
		},
	}}}
	create := func() fileAnswer {
		return f.do(t, f.admin, `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`,
			map[string]any{"input": map[string]any{"parent": f.space, "blueprint": blueprint}})
	}
	_, err := f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 1`)
	require.NoError(t, err)
	refused := create()
	require.Equal(t, []string{"VALIDATION"}, refused.codes(), "%+v", refused.Errors)
	var children, files int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM profile WHERE display_name='Two independent files'),
 (SELECT count(*) FROM file WHERE content_hash=$1)`, f.fileHash(t, source)).Scan(&children, &files))
	require.Equal(t, []int{0, 1}, []int{children, files}, "quota refusal leaves neither child space nor copies")
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 2`)
	require.NoError(t, err)
	failQuery := "SetGraphSpaceCopy"
	f.faults.fail.Store(&failQuery)
	failed := create()
	f.faults.fail.Store(nil)
	require.NotEmpty(t, failed.Errors)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1`, f.fileHash(t, source)).Scan(&files))
	require.Equal(t, 1, files, "a failed text rewrite rolls back the copies")
	answer := create()
	require.Empty(t, answer.Errors)
	var copied struct {
		CreateSpace struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &copied))
	id := copied.CreateSpace.Node.ID
	var body string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT description FROM profile WHERE entity_id=$1`, id).Scan(&body))
	uses := strings.Fields(body)
	require.Len(t, uses, 3)
	require.NotContains(t, uses, address)
	require.NotContains(t, uses, secondAddress)
	require.Equal(t, uses[0], uses[2], "both links to the first source name the one new use")
	require.NotEqual(t, uses[0], uses[1])
	for index, prior := range []uuid.UUID{source, second} {
		file := uuid.MustParse(strings.TrimPrefix(uses[index], "/api/files/"))
		require.Equal(t, f.fileHash(t, prior), f.fileHash(t, file))
		present, _ := f.ownerRow(t, id, file)
		require.True(t, present)
	}
}

func TestPostBlueprintGivesEachVisualItsOwnFileID(t *testing.T) {
	f := newFileFixture(t)
	postControlsStage(t, &documentFixture{pool: f.pool, space: f.space, admin: f.admin})
	source := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	digest := fmt.Sprintf("%x", f.fileHash(t, source))
	blueprint := postControlsBlueprint("text", "Blueprint with two visuals", map[string]any{}, nil)
	blueprint["files"] = []any{
		map[string]any{"owner": "post", "asset": digest, "role": "avatar", "alt": "Original avatar"},
		map[string]any{"owner": "post", "asset": digest, "role": "card", "alt": "Original card"},
	}
	blueprint["assets"] = map[string]any{digest: map[string]any{"digest": digest, "size": 1}}
	address := "/api/files/" + source.String()
	blueprint["bindings"].(map[string]any)["assets"] = map[string]any{digest: address}
	blueprint["nodes"].([]any)[0].(map[string]any)["profile"].(map[string]any)["description"] = address
	var role uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM attribute_type WHERE namespace='core.link_role' AND name='reference'`).Scan(&role))
	blueprint["links"] = []any{
		map[string]any{"owner": "post", "asset": digest, "role": role, "uri": "blueprint-asset://" + digest, "sort_order": 1},
		map[string]any{"owner": "post", "role": role, "uri": "https://example.test/", "sort_order": 2},
	}
	create := func() fileAnswer {
		return f.do(t, f.admin, postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": f.space, "blueprint": blueprint}})
	}
	for _, statement := range []string{"OwnerTexts", "RewriteOwnerTexts"} {
		f.faults.fail.Store(&statement)
		failed := create()
		f.faults.fail.Store(nil)
		require.NotEmpty(t, failed.Errors)
		var copies int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1 AND id<>$2`, f.fileHash(t, source), source).Scan(&copies))
		require.Zero(t, copies)
	}
	f.faults.sourceReads.Store(0)
	created := create()
	require.Empty(t, created.Errors)
	require.EqualValues(t, 1, f.faults.sourceReads.Load(), "one source READ across the text, link and both visuals")
	var response struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(created.Data, &response))
	owner := response.CreatePost.Node.ID
	var avatar, card, carried uuid.UUID
	var avatarAlt, cardAlt, description, uri string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.avatar_file_id,p.card_file_id,p.avatar_alt,p.card_alt,p.description,l.file_id,l.uri
 FROM profile p JOIN link l ON l.owner_entity_id=p.entity_id AND l.file_id IS NOT NULL WHERE p.entity_id=$1`,
		owner).Scan(&avatar, &card, &avatarAlt, &cardAlt, &description, &carried, &uri))
	require.Len(t, map[uuid.UUID]bool{avatar: true, card: true, carried: true}, 3)
	require.Equal(t, "/api/files/"+carried.String(), description)
	require.Equal(t, description, uri)
	require.Equal(t, []string{"Original avatar", "Original card"}, []string{avatarAlt, cardAlt})
	for _, file := range []uuid.UUID{avatar, card, carried} {
		require.NotEqual(t, source, file)
		require.Equal(t, f.fileHash(t, source), f.fileHash(t, file))
		present, _ := f.ownerRow(t, owner, file)
		require.True(t, present)
	}
	var copies int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1 AND id<>$2`, f.fileHash(t, source), source).Scan(&copies))
	require.Equal(t, 3, copies)
}

func TestSpaceTemplateCopiesLegacySharedVisualsAndPreservesExternalLinks(t *testing.T) {
	f := newFileFixture(t)
	var template, body, bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Shared visual template',p_created_by=>$2),'space') RETURNING id`, f.space, f.admin).Scan(&template))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Template body',
 '{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',
 p_created_by=>$3)`, template, "shared-visual-template", f.admin).Scan(&body))
	postControlsStage(t, &documentFixture{pool: f.pool, space: body, admin: f.admin})
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_bucket($1)`, body).Scan(&bucket))
	source := f.upload(t, bucket, f.admin, "image/png", 300, 300)
	second := f.upload(t, bucket, f.admin, "image/png", 300, 300)
	address := "/api/files/" + source.String()
	secondAddress := "/api/files/" + second.String()
	external := "https://files.example.net/p'" + address
	externalLink := "[external](" + external + ")"
	description := externalLink + "[first](<" + address + ">)[second](" + secondAddress + ") " + external
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `UPDATE profile SET avatar_file_id=$2,card_file_id=$2,description=$3 WHERE entity_id=$1`, body, source, address+" "+secondAddress)
		if err != nil {
			return err
		}
		_, err = tx.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id IN ($2,$3)`, body, source, second)
		if err != nil {
			return err
		}
		_, err = tx.Exec(t.Context(), `INSERT INTO link(owner_entity_id,role,uri,description,created_by)
 SELECT $1,a.id,$2,$3,$4 FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='website'`, body, external, description, f.admin)
		return err
	}))
	sourceLocator := uuid.New()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO link(id,owner_entity_id,role,uri,file_id,created_by)
 VALUES($1,$2,link_protocol_role('mxc_avatar'),'mxc://core/'||$1::uuid,$3,$4)`, sourceLocator, body, source, f.admin)
	require.NoError(t, err)
	blueprint := map[string]any{"v": 1, "root": "space", "nodes": []any{map[string]any{
		"key": "space", "parent": nil, "type": "space", "profile": map[string]any{"display_name": "Clone shared template visuals"},
	}}}
	create := func() fileAnswer {
		return f.do(t, f.admin, `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`,
			map[string]any{"input": map[string]any{"parent": f.space, "template": template, "blueprint": blueprint}})
	}
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 3`)
	require.NoError(t, err)
	refused := create()
	require.Equal(t, []string{"VALIDATION"}, refused.codes(), "%+v", refused.Errors)
	checkRollback := func() {
		var clones, copies int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM profile WHERE display_name='Clone shared template visuals'),
 (SELECT count(*) FROM file WHERE content_hash=$1 AND bucket_id<>$2)`, f.fileHash(t, source), bucket).Scan(&clones, &copies))
		require.Equal(t, []int{0, 0}, []int{clones, copies})
	}
	checkRollback()
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 4`)
	require.NoError(t, err)
	failQuery := "SetProfileSlotFile"
	f.faults.fail.Store(&failQuery)
	failed := create()
	f.faults.fail.Store(nil)
	require.NotEmpty(t, failed.Errors)
	checkRollback()
	answer := create()
	require.Empty(t, answer.Errors)
	var copied struct {
		CreateSpace struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &copied))
	owner := copied.CreateSpace.Node.ID
	var avatar, card uuid.UUID
	var copiedURI, copiedDescription, copiedProfile string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.avatar_file_id,p.card_file_id,l.uri,l.description,p.description FROM profile p
 JOIN link l ON l.owner_entity_id=p.entity_id WHERE p.entity_id=$1 AND l.uri=$2`, owner, external).Scan(&avatar, &card, &copiedURI, &copiedDescription, &copiedProfile))
	require.Equal(t, external, copiedURI)
	require.NotEqual(t, avatar, card)
	require.True(t, strings.HasPrefix(copiedDescription, externalLink), copiedDescription)
	firstLink, rest, ok := strings.Cut(strings.TrimPrefix(copiedDescription, externalLink+"[first](</api/files/"), ">)[second](/api/files/")
	require.True(t, ok, copiedDescription)
	secondLink, suffix, ok := strings.Cut(rest, ") ")
	require.True(t, ok, copiedDescription)
	require.Equal(t, external, suffix)
	require.Equal(t, "/api/files/"+firstLink+" /api/files/"+secondLink, copiedProfile, "one text use per source across the profile and link description")
	uses := map[uuid.UUID]uuid.UUID{avatar: source, card: source, uuid.MustParse(firstLink): source, uuid.MustParse(secondLink): second}
	require.Len(t, uses, 4)
	for file, original := range uses {
		require.NotEqual(t, original, file)
		require.Equal(t, f.fileHash(t, original), f.fileHash(t, file))
		present, _ := f.ownerRow(t, owner, file)
		require.True(t, present)
	}
	var locator, locatorFile uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id,file_id FROM link
 WHERE owner_entity_id=$1 AND role=link_protocol_role('mxc_avatar')`, owner).Scan(&locator, &locatorFile))
	require.NotEqual(t, sourceLocator, locator)
	require.Equal(t, avatar, locatorFile)
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=entity_bucket($1)`, owner).Scan(&count))
	require.Equal(t, 4, count, "two visual uses and two link sources, each charged as one file row")
}

func TestPostResponseDefaultsKeepAnOwnedFileUse(t *testing.T) {
	f := newFileFixture(t)
	postControlsStage(t, &documentFixture{pool: f.pool, space: f.space, admin: f.admin})
	definition := map[string]any{"title": "Form", "questions": []any{
		map[string]any{"id": uuid.New(), "prompt": "Question", "type": "short_text", "required": true},
	}}
	blueprint := postControlsBlueprint("form", "Form", map[string]any{
		"response_defaults": definition, "response_policy": map[string]any{"read": "all", "who": "members", "accept_new": true},
	}, nil)
	answer := f.do(t, f.admin, postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": f.space, "blueprint": blueprint}})
	require.Empty(t, answer.Errors)
	var created struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &created))
	owner := created.CreatePost.Node.ID
	source := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	original := "/api/files/" + source.String()
	definition["description"] = original
	edit := func() fileAnswer {
		return f.do(t, f.admin, `mutation($id:UUID!,$defaults:JSON!){updatePost(id:$id,responseDefaults:$defaults){node{id}}}`,
			map[string]any{"id": owner, "defaults": definition})
	}
	_, err := f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=entity_bucket($1)`, owner)
	require.NoError(t, err)
	require.Equal(t, []string{"VALIDATION"}, edit().codes())
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=entity_bucket($1)`, owner)
	require.NoError(t, err)
	require.Empty(t, edit().Errors)
	var saved string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT response_defaults->>'description' FROM post WHERE id=$1`, owner).Scan(&saved))
	require.NotEqual(t, original, saved)
	file, err := uuid.Parse(strings.TrimPrefix(saved, "/api/files/"))
	require.NoError(t, err)
	require.Equal(t, f.fileHash(t, source), f.fileHash(t, file))
	present, _ := f.ownerRow(t, owner, file)
	require.True(t, present)
	definition["description"] = saved
	require.Empty(t, edit().Errors)
	var rows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1`, f.fileHash(t, source)).Scan(&rows))
	require.Equal(t, 2, rows)
}

func TestAttachFileOrdersAGalleryAndAttachesPlainFiles(t *testing.T) {
	f := newFileFixture(t)
	images := []uuid.UUID{f.upload(t, f.post, f.admin, "image/png", 800, 400), f.upload(t, f.post, f.admin, "image/jpeg", 400, 400),
		f.upload(t, f.post, f.admin, "image/webp", 300, 600)}
	for _, image := range images {
		require.Empty(t, f.attach(t, f.admin, f.post, image, "gallery", map[string]any{"alt": "an image"}))
	}
	require.Empty(t, f.attach(t, f.admin, f.post, images[2], "gallery", map[string]any{"sort": 0, "alt": "first now", "ratio": 2.5}))
	type item struct {
		File    uuid.UUID
		Sort    int
		Alt     *string
		Name    *string
		Ratio   *float64
		Creator uuid.UUID
	}
	gallery := func() []item {
		t.Helper()
		rows, err := f.pool.Query(t.Context(), `SELECT file_id,sort_order,alt,display_name,aspect_ratio::float8,created_by FROM gallery_item
 WHERE owner_entity_id=$1 ORDER BY sort_order,id`, f.post)
		require.NoError(t, err)
		items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[item])
		require.NoError(t, err)
		return items
	}
	text, first, shown := "an image", "first now", "Shown gallery"
	square, wide, given := 1.0, 2.0, 2.5
	require.Equal(t, []item{{images[2], 0, &first, &shown, &given, f.admin}, {images[0], 1, &text, &shown, &wide, f.admin},
		{images[1], 2, &text, &shown, &square, f.admin}}, gallery(), "appended from 1, then one moved first in place")
	var read struct {
		Node struct {
			Content struct {
				Images []struct {
					Alt  string
					File struct{ URL string }
				}
			}
		}
	}
	answer := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Post{content{... on GalleryContent{images{alt file{url}}}}}}}`, map[string]any{"id": f.post})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.NoError(t, json.Unmarshal(answer.Data, &read))
	require.Len(t, read.Node.Content.Images, 3)
	require.Equal(t, "/api/files/"+images[2].String(), read.Node.Content.Images[0].File.URL, "the post reads its gallery in order")
	require.Equal(t, "first now", read.Node.Content.Images[0].Alt)
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, f.post, images[1], "gallery", map[string]any{"ratio": 101}))
	require.Empty(t, f.detach(t, f.admin, f.post, images[0], "gallery"))
	require.Len(t, gallery(), 2)
	present, _ := f.ownerRow(t, f.post, images[0])
	require.False(t, present)
	require.Equal(t, []string{"NOT_FOUND"}, f.detach(t, f.admin, f.post, images[0], "gallery"))

	notes := f.upload(t, f.space, f.member, "application/pdf", 0, 0)
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.member, f.space, notes, "attachment", map[string]any{"alt": "x"}), "an attachment has no alt")
	require.Empty(t, f.attach(t, f.member, f.space, notes, "attachment", nil), "a member's FILE_UPLOAD on the space")
	present, by := f.ownerRow(t, f.space, notes)
	require.True(t, present)
	require.Equal(t, f.member, *by)
	require.Equal(t, "attached", f.attachment(t, notes))
	require.Empty(t, f.attach(t, f.member, f.space, notes, "attachment", nil), "again, unchanged")
	require.Equal(t, []string{"NOT_FOUND"}, f.detach(t, f.outsider, f.space, notes, "attachment"))
	require.Empty(t, f.detach(t, f.member, f.space, notes, "attachment"))
	present, _ = f.ownerRow(t, f.space, notes)
	require.False(t, present)

	for _, image := range images[1:] {
		require.Empty(t, f.detach(t, f.admin, f.post, image, "gallery"))
	}
	negative := f.upload(t, f.post, f.admin, "image/png", 400, 400)
	automatic := f.upload(t, f.post, f.admin, "image/png", 400, 400)
	require.Empty(t, f.attach(t, f.admin, f.post, negative, "gallery", map[string]any{"sort": -3}))
	require.Empty(t, f.attach(t, f.admin, f.post, automatic, "gallery", nil))
	items := gallery()
	require.Len(t, items, 2)
	require.Equal(t, []int{-3, -2}, []int{items[0].Sort, items[1].Sort})

	postControlsStage(t, &documentFixture{pool: f.pool, space: f.space, admin: f.admin})
	blueprint := postControlsBlueprint("gallery", "Gallery with negative order", map[string]any{}, nil)
	assets, bindings := make(map[string]any), make(map[string]any)
	files := make([]map[string]any, 0, 2)
	for _, source := range []uuid.UUID{negative, automatic} {
		digest := fmt.Sprintf("%x", f.fileHash(t, source))
		assets[digest] = map[string]any{"digest": digest, "size": 1}
		bindings[digest] = "/api/files/" + source.String()
		files = append(files, map[string]any{"owner": "post", "asset": digest, "role": "gallery"})
	}
	files[0]["sort_order"] = -3
	blueprint["assets"], blueprint["files"] = assets, files
	blueprint["bindings"].(map[string]any)["assets"] = bindings
	answer = f.do(t, f.admin, postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": f.space, "blueprint": blueprint}})
	require.Empty(t, answer.Errors)
	var created struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &created))
	var orders []int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(sort_order ORDER BY sort_order)
 FROM gallery_item WHERE owner_entity_id=$1`, created.CreatePost.Node.ID).Scan(&orders))
	require.Equal(t, []int{-3, -2}, orders, "the implicit item follows the first explicit item of the new gallery")
}

// TestFileWritesLeaveNothingOnAFailedStatement: attachFile and detachFile are one transaction each, so a statement that fails
// at any step leaves the slot, the gallery, the file's owner and the attachment record as they were, and the Storage tab answers
// an error rather than a partial page; a malformed slot declaration fails loudly; an image slot needs a profile and an
// undeclared destination is refused before anything is read.
func TestFileWritesLeaveNothingOnAFailedStatement(t *testing.T) {
	f := newFileFixture(t)
	failing := func(statement string) func() {
		f.faults.fail.Store(&statement)
		return func() { f.faults.fail.Store(nil) }
	}
	avatar := f.upload(t, f.space, f.admin, "image/png", 400, 400)
	for _, statement := range []string{"AttachableFile", "SetProfileSlotFile", "SetImageAspectRatio", "ReferenceAdmittedFiles"} {
		restore := failing(statement)
		require.NotEmpty(t, f.attach(t, f.admin, f.space, avatar, "avatar", nil), statement)
		restore()
		present, _ := f.ownerRow(t, f.space, avatar)
		require.False(t, present, statement)
		require.Equal(t, "never", f.attachment(t, avatar), statement)
		var slot *uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT avatar_file_id FROM profile WHERE entity_id=$1`, f.space).Scan(&slot))
		require.Nil(t, slot, statement)
	}
	image := f.upload(t, f.post, f.admin, "image/png", 400, 400)
	restore := failing("SetGalleryItem")
	require.NotEmpty(t, f.attach(t, f.admin, f.post, image, "gallery", nil))
	restore()
	require.Empty(t, f.attach(t, f.admin, f.post, image, "gallery", nil))
	for _, statement := range []string{"AttachableFile", "RemoveGalleryItem", "ReleaseOwnerFile"} {
		restore := failing(statement)
		require.NotEmpty(t, f.detach(t, f.admin, f.post, image, "gallery"), statement)
		restore()
		var items int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM gallery_item WHERE owner_entity_id=$1 AND file_id=$2`, f.post, image).Scan(&items))
		require.Equal(t, 1, items, statement)
		present, _ := f.ownerRow(t, f.post, image)
		require.True(t, present, statement)
	}
	for _, statement := range []string{"StorageResource", "StorageFiles", "ReadSubtreePage"} {
		restore := failing(statement)
		_, answer := f.storageTab(t, f.admin, map[string]any{"resource": f.space})
		restore()
		require.NotEmpty(t, answer.Errors, statement)
	}

	require.Equal(t, []string{"VALIDATION"}, f.detach(t, f.admin, f.space, avatar, "poster"))
	var room uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH e AS MATERIALIZED (SELECT create_entity_with_profile('room',$1,NULL,NULL,p_created_by=>$2) AS id)
 INSERT INTO room(id,kind) SELECT id,'comments' FROM e RETURNING id`, f.post, f.admin).Scan(&room))
	unprofiled := f.upload(t, f.post, f.admin, "image/png", 400, 400)
	require.Equal(t, []string{"VALIDATION"}, f.attach(t, f.admin, room, unprofiled, "avatar", nil), "an image slot needs a profile")
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_type_config SET options=jsonb_set(options,'{visual_constraints}','"broken"') WHERE entity_type='platform'`)
	require.NoError(t, err)
	require.NotEmpty(t, f.attach(t, f.admin, f.space, avatar, "avatar", nil), "a malformed slot declaration fails loudly")
	require.Equal(t, "never", f.attachment(t, avatar))
}

// TestGalleryReorderKeepsEachItemsName: reordering a gallery is attaching its images again with their new sortOrder; the read
// serves the images in that order, each item keeps its stored name, which the editor never reads (attachFile:
// alt, sortOrder and aspectRatio change in place), and a reorder needs UPDATE on the post.
func TestGalleryReorderKeepsEachItemsName(t *testing.T) {
	f := newFileFixture(t)
	images := []uuid.UUID{f.upload(t, f.post, f.admin, "image/png", 800, 400), f.upload(t, f.post, f.admin, "image/jpeg", 400, 400),
		f.upload(t, f.post, f.admin, "image/webp", 300, 600)}
	for i, image := range images {
		require.Empty(t, f.attach(t, f.admin, f.post, image, "gallery", map[string]any{"name": fmt.Sprintf("photo-%d", i), "alt": "an image"}))
	}
	order := func() []uuid.UUID {
		t.Helper()
		var read struct {
			Node struct {
				Content struct {
					Images []struct{ File struct{ ID uuid.UUID } }
				}
			}
		}
		answer := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Post{content{... on GalleryContent{images{file{id}}}}}}}`, map[string]any{"id": f.post})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		require.NoError(t, json.Unmarshal(answer.Data, &read))
		ids := make([]uuid.UUID, 0, len(read.Node.Content.Images))
		for _, image := range read.Node.Content.Images {
			ids = append(ids, image.File.ID)
		}
		return ids
	}
	require.Equal(t, images, order(), "appended in upload order")
	reordered := []uuid.UUID{images[2], images[0], images[1]}
	for i, image := range reordered {
		require.Empty(t, f.attach(t, f.admin, f.post, image, "gallery", map[string]any{"name": "unknown to the editor", "sort": i, "alt": "an image"}))
	}
	require.Equal(t, reordered, order(), "the post reads its gallery in the new order")
	rows, err := f.pool.Query(t.Context(), `SELECT display_name FROM gallery_item WHERE owner_entity_id=$1 ORDER BY sort_order,id`, f.post)
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"photo-2", "photo-0", "photo-1"}, names, "each item keeps its name")

	require.Equal(t, []string{"FORBIDDEN"}, f.attach(t, f.member, f.post, images[1], "gallery", map[string]any{"sort": -1}), "a member without UPDATE")
	require.Equal(t, []string{"NOT_FOUND"}, f.attach(t, f.outsider, f.post, images[1], "gallery", map[string]any{"sort": -1}), "a reader without READ")
	require.Equal(t, reordered, order(), "refused reorders change nothing")
}
