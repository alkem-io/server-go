package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

const platformUploadMutation = `mutation($owner:UUID!,$mime:String!,$destination:String!){requestUpload(owner:$owner,mime:$mime,size:64,
 action:"CREATE_AND_ATTACH",destination:$destination,displayName:"image.png"){token url}}`

var platformUploadFileRef = regexp.MustCompile(`/api/files/([0-9a-f-]{36})`)

// platformUploadStack drives the served upload flow: requestUpload over GraphQL, the token the file container verifies,
// the publication the container commits, and the file container's read verdict.
type platformUploadStack struct {
	f        *documentFixture
	verifier *httpadapter.UploadTokenCodec
	verdicts http.Handler
}

func newPlatformUploadStack(t *testing.T) *platformUploadStack {
	t.Helper()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	private, err := base64.StdEncoding.DecodeString(os.Getenv("UPLOAD_PRIVATE_KEY"))
	require.NoError(t, err)
	verifier, err := httpadapter.NewUploadTokenVerifier(map[string]ed25519.PublicKey{
		os.Getenv("UPLOAD_KEY_ID"): ed25519.PrivateKey(private).Public().(ed25519.PublicKey)})
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('platform-upload','fs','/p',10)
 ON CONFLICT DO NOTHING`)
	require.NoError(t, err)
	router := chi.NewRouter()
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: f.store}, func(next http.Handler) http.Handler { return next })
	return &platformUploadStack{f: f, verifier: verifier, verdicts: router}
}

// request asks for an upload token as actor and returns the error codes; on success it returns the verified claims.
func (s *platformUploadStack) request(t *testing.T, actor, owner uuid.UUID, destination string) (app.UploadClaims, []string) {
	t.Helper()
	var data struct {
		RequestUpload struct{ Token, URL string }
	}
	codes := s.f.call(t, actor, platformUploadMutation, map[string]any{"owner": owner, "mime": "image/png", "destination": destination}, &data)
	if len(codes) > 0 {
		return app.UploadClaims{}, codes
	}
	require.Equal(t, "/api/storage/"+owner.String()+"/files", data.RequestUpload.URL)
	claims, err := s.verifier.VerifyUpload(t.Context(), data.RequestUpload.Token, time.Now())
	require.NoError(t, err)
	require.Equal(t, owner, claims.Owner)
	require.Equal(t, actor, claims.Effective)
	return claims, nil
}

// publish commits the file the container would store for the verified claims, as the file container's PUT does.
func (s *platformUploadStack) publish(t *testing.T, actor uuid.UUID, claims app.UploadClaims) uuid.UUID {
	t.Helper()
	content := []byte("png " + claims.FileID.String())
	name := sha256.Sum256([]byte("blob-name:" + string(content)))
	metadata, err := json.Marshal(map[string]any{"format": "image/png", "format_version": 1, "imageWidth": 400, "imageHeight": 400})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	uploaded, err := s.f.store.PublishFile(ctx, app.FilePublication{
		Upload: app.FileUpload{UploadClaims: claims, Name: "image.png"},
		Blob:   app.Blob{Name: hex.EncodeToString(name[:]), Hash: sha256.Sum256(content), Size: int64(len(content))},
		MIME:   "image/png", Metadata: metadata, StagedAt: time.Now(),
	}, func(_ context.Context, _, _ string) error { return nil })
	require.NoError(t, err)
	require.Equal(t, claims.FileID, uploaded.ID)
	return uploaded.ID
}

// reads answers the file container's verdict for actor reading file through its locator.
func (s *platformUploadStack) reads(t *testing.T, actor, file uuid.UUID) bool {
	t.Helper()
	body, err := json.Marshal(app.FileAuthzCheckRequest{File: file, Actor: &actor})
	require.NoError(t, err)
	response := httptest.NewRecorder()
	s.verdicts.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/authz/file", bytes.NewReader(body)))
	require.Contains(t, []int{http.StatusOK, http.StatusForbidden}, response.Code, response.Body.String())
	return response.Code == http.StatusOK
}

func (s *platformUploadStack) platform(t *testing.T) uuid.UUID {
	t.Helper()
	var platform uuid.UUID
	require.NoError(t, s.f.pool.QueryRow(t.Context(), `SELECT platform_id()`).Scan(&platform))
	return platform
}

// The copy of each mentioned file that the owner's saved description now names.
func (s *platformUploadStack) ownedCopies(t *testing.T, owner uuid.UUID) []uuid.UUID {
	t.Helper()
	var description string
	require.NoError(t, s.f.pool.QueryRow(t.Context(), `SELECT description FROM profile WHERE entity_id=$1`, owner).Scan(&description))
	matches := platformUploadFileRef.FindAllStringSubmatch(description, -1)
	copies := make([]uuid.UUID, 0, len(matches))
	for _, match := range matches {
		id := uuid.MustParse(match[1])
		var holder *uuid.UUID
		require.NoError(t, s.f.pool.QueryRow(t.Context(), `SELECT owner_entity_id FROM file WHERE id=$1`, id).Scan(&holder))
		require.NotNil(t, holder, "the saved description names an owned file")
		require.Equal(t, owner, *holder)
		copies = append(copies, id)
	}
	return copies
}

// TestForumImagesUploadToThePlatformAndReachEveryReader is the forum's inline-image flow: a registered
// user with no other role writes an image to the platform, which they hold FILE_UPLOAD on but cannot READ; the image is
// copied onto the discussion that names it, on create and on edit, and every reader of the discussion reads the copy.
func TestForumImagesUploadToThePlatformAndReachEveryReader(t *testing.T) {
	s := newPlatformUploadStack(t)
	f := s.f
	platform := s.platform(t)
	author, reader := f.outsider, f.member
	help := forumCategory(t, f, "help")

	var visible struct{ Node *struct{ ID uuid.UUID } }
	require.Empty(t, f.call(t, author, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": platform}, &visible))
	require.Nil(t, visible.Node, "the platform stays unreadable to a registered user; only its FILE_UPLOAD grant admits the upload")

	for _, destination := range []string{"inline", "attachment"} {
		claims, codes := s.request(t, author, platform, destination)
		require.Empty(t, codes, destination)
		require.Equal(t, destination, claims.Destination.Slot)
	}

	created, codes := s.request(t, author, platform, "inline")
	require.Empty(t, codes)
	staged := s.publish(t, author, created)
	require.True(t, s.reads(t, author, staged), "the uploader reads their own staged image")
	require.False(t, s.reads(t, reader, staged), "nobody else reads the image before a discussion names it")

	blueprint := postControlsBlueprint("text", "Forum topic with an image", map[string]any{}, nil)
	blueprint["nodes"].([]any)[0].(map[string]any)["profile"] = map[string]any{"display_name": "Forum topic with an image",
		"description": "Look: ![diagram](/api/files/" + staged.String() + ")"}
	discussion, codes := postControlsCreate(t, f, author, help, blueprint)
	require.Empty(t, codes)
	copies := s.ownedCopies(t, discussion)
	require.Len(t, copies, 1, "the new discussion owns a copy of the staged image")
	for name, actor := range map[string]uuid.UUID{"author": author, "another user": reader, "signed out": entity.AnonymousActorID} {
		require.True(t, s.reads(t, actor, copies[0]), name)
	}

	// A forum discussion is edited by the forum's moderators (post under forum: UPDATE from the forum, rule 5); the
	// moderator's own platform upload reaches readers the same way.
	moderator := f.admin
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, moderator)
	require.NoError(t, err)
	edited, codes := s.request(t, moderator, platform, "inline")
	require.Empty(t, codes)
	added := s.publish(t, moderator, edited)
	var updated map[string]any
	require.Empty(t, f.call(t, moderator, `mutation($id:UUID!,$body:String!){updatePost(id:$id,about:{description:$body}){node{id}}}`,
		map[string]any{"id": discussion, "body": "Look: ![diagram](/api/files/" + copies[0].String() + ") and ![more](/api/files/" + added.String() + ")"}, &updated))
	after := s.ownedCopies(t, discussion)
	require.Len(t, after, 2)
	require.Equal(t, copies[0], after[0], "the image the discussion already owns is kept")
	require.NotEqual(t, added, after[1], "the edit's new image is copied onto the discussion")
	for name, actor := range map[string]uuid.UUID{"author": author, "another user": reader, "signed out": entity.AnonymousActorID} {
		require.True(t, s.reads(t, actor, after[1]), name)
	}
}

// TestPlatformUploadStillRefusesWithoutTheGrant keeps the refusals around the platform's FILE_UPLOAD grant: a signed-out
// caller holds no FILE_UPLOAD there, and a face slot needs UPDATE, which no registered user holds.
func TestPlatformUploadStillRefusesWithoutTheGrant(t *testing.T) {
	s := newPlatformUploadStack(t)
	platform := s.platform(t)
	_, codes := s.request(t, entity.AnonymousActorID, platform, "inline")
	require.Equal(t, []string{"FORBIDDEN"}, codes, "signed out: no FILE_UPLOAD on the platform")
	for _, destination := range []string{"avatar", "banner", "card"} {
		_, codes := s.request(t, s.f.outsider, platform, destination)
		require.Equal(t, []string{"NOT_FOUND"}, codes, destination+": no UPDATE and no READ keeps the platform hidden")
	}
}

// TestUserAvatarUploadAttachesAndIsReadByOthers is the profile avatar flow: a user uploads their own avatar, the
// publication fills the profile's avatar slot, and another user reads it; nobody uploads to someone else's avatar.
func TestUserAvatarUploadAttachesAndIsReadByOthers(t *testing.T) {
	s := newPlatformUploadStack(t)
	f := s.f
	user, other := f.member, f.outsider

	claims, codes := s.request(t, user, user, "avatar")
	require.Empty(t, codes)
	require.Equal(t, "avatar", claims.Destination.Slot)
	avatar := s.publish(t, user, claims)
	var slot *uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT avatar_file_id FROM profile WHERE entity_id=$1`, user).Scan(&slot))
	require.NotNil(t, slot)
	require.Equal(t, avatar, *slot, "the publication attaches the upload to the profile's avatar slot")
	require.True(t, s.reads(t, user, avatar))
	require.True(t, s.reads(t, other, avatar), "another user reads the avatar")

	_, codes = s.request(t, other, user, "avatar")
	require.Equal(t, []string{"FORBIDDEN"}, codes, "another user reads the profile but cannot upload its avatar")
}
