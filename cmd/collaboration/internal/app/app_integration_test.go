//go:build integration

package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/antst/go-yjs/protocol"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/persistence/fileservice"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/app"
	coreconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type nativeCollaborationFixture struct {
	pool            *pgxpool.Pool
	cfg             *config.Config
	fileAddress     string
	actor, space    uuid.UUID
	document, board uuid.UUID
}

func newNativeCollaborationFixture(t *testing.T) nativeCollaborationFixture {
	t.Helper()
	fileBinary, brokerURL := os.Getenv("COLLAB_TEST_FILE_BINARY"), os.Getenv("NATS_URL")
	require.NotEmpty(t, fileBinary, "use the cmd/file binary under test")
	require.NotEmpty(t, brokerURL, "use an empty JetStream server")
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	fixtureURL, err := url.Parse(coreconfig.IntegrationDatabaseURL())
	require.NoError(t, err)
	fixtureURL.Path = "/" + pool.Config().ConnConfig.Database
	dbURL := fixtureURL.String()
	var actor, space, document, board uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph('collab-editor','editor@test.invalid','Test','Editor','Test Editor')->>'user_id')::uuid`).Scan(&actor))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'collab-test','Test','{
 "allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, actor).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Memo',NULL,NULL,$2,'richtext'),'richtext','standalone')
 RETURNING id`, space, actor).Scan(&document))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Board',NULL,NULL,$2,'excalidraw'),'excalidraw','standalone')
 RETURNING id`, space, actor).Scan(&board))

	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('fixture','fs',$1)`, t.TempDir())
	require.NoError(t, err)

	core := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var check app.EntityAuthzCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&check); err != nil || (check.Entity != document && check.Entity != board) || check.Actor != actor ||
			(check.Privilege != "READ" && check.Privilege != "UPDATE_CONTENT") || r.URL.Path != "/internal/authz/entity" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"code":"FORBIDDEN"}`)
			return
		}
		_, _ = io.WriteString(w, `{"allowed":true}`)
	}))
	core.Config.Protocols = new(http.Protocols)
	core.Config.Protocols.SetUnencryptedHTTP2(true)
	core.Start()
	t.Cleanup(core.Close)

	fileAddress, filePort := testAddress(t), strings.Split(testAddress(t), ":")[1]
	pub, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	file := exec.CommandContext(ctx, fileBinary)
	file.Env = append(os.Environ(),
		"DATABASE_URL="+dbURL, "DB_TRANSACTION_TIMEOUT=10s",
		"CORE_INTERNAL_URL="+core.URL, "FILE_CACHE_DIR="+t.TempDir(), "FILE_CACHE_BYTES=1048576",
		"FILE_PORT="+filePort, "FILE_INTERNAL_ADDRESS="+fileAddress, "FILE_REPLICA_INTERVAL=1s",
		"UPLOAD_PUBLIC_KEYS={\"fixture\":\""+base64.StdEncoding.EncodeToString(pub)+"\"}",
	)
	file.Stdout, file.Stderr = os.Stdout, os.Stderr
	require.NoError(t, file.Start())
	t.Cleanup(func() {
		_ = file.Process.Kill()
		_ = file.Wait()
	})
	require.Eventually(t, func() bool {
		res, err := http.Get("http://127.0.0.1:" + filePort + "/health")
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, 10*time.Second, 30*time.Millisecond)

	cfg := standaloneConfig()
	cfg.MetadataStore, cfg.CheckpointStore = config.MetadataStorePostgres, config.CheckpointStoreFileService
	cfg.DB = coreconfig.DB{URL: dbURL, TransactionTimeout: 10 * time.Second}
	cfg.NATSURL = brokerURL
	cfg.FileService.BaseURL = "http://" + fileAddress
	cfg.AuthMode, cfg.AuthZMode, cfg.Auth.ActorIDHeader = config.AuthModeHeader, config.AuthZModeEval, "X-Alkemio-Actor-Id"
	cfg.AuthZEval = config.AuthZEvalConfig{ServiceURL: core.URL, BreakerFailureThreshold: 3, BreakerTimeoutSeconds: 5, BreakerHalfOpenMaxReqs: 1}
	cfg.Limits.SaveDebounceMillis, cfg.Limits.IdleReleaseSeconds = 20, 0
	return nativeCollaborationFixture{pool: pool, cfg: cfg, fileAddress: fileAddress, actor: actor, space: space, document: document, board: board}
}

func TestNativeCollaborationRoundTrip(t *testing.T) {
	t.Run("live rooms", checkNativeLiveRooms)
	t.Run("startup preview recovery", checkNativeStartupPreviews)
	t.Run("initial previews", checkNativeInitialPreviews)
	t.Run("whiteboard preview settings", checkNativeWhiteboardPreviewSettings)
	t.Run("large saved boards", checkNativeLargeBoards)
}

// checkNativeLargeBoards saves boards above the old 1 MiB derived-read cap, the largest with more than 2,600 deleted
// elements, and one past MAX_DOC_BYTES: start-up recovery previews the first two and their text is searchable; the
// third is refused like an oversized save.
func checkNativeLargeBoards(t *testing.T) {
	native := newNativeCollaborationFixture(t)
	native.cfg.Limits.MaxDocBytes = 30 << 20
	ctx := t.Context()
	deps, cleanup, err := buildDeps(ctx, native.cfg, zap.NewNop())
	require.NoError(t, err)
	defer cleanup()
	// The renderer bounds painted work (elements, points, SVG bytes), so the bulk is deleted elements: they travel in the
	// snapshot but are neither drawn nor searched.
	chunk := strings.Repeat("deleted history ", 256)
	boards := map[uuid.UUID]bool{}
	for _, size := range []int{2 << 20, 30<<20 - 192<<10, 30<<20 + 512<<10} {
		doc := ycrdt.NewDoc("large-board")
		elements := doc.GetMap("elements")
		for i := range size / (2*len(chunk) + 224) {
			text, id := chunk, fmt.Sprintf("e%05d", i)
			if i == 0 {
				text = "large board marker"
			}
			elements.Set(id, ycrdt.NewYMap(map[string]any{"id": id, "index": "a" + id, "type": "text", "x": 0., "y": 0.,
				"width": 200., "height": 25., "opacity": 100., "text": text, "originalText": text, "fontSize": 20.,
				"fontFamily": 5., "lineHeight": 1.25, "strokeColor": "#1e1e1e", "backgroundColor": "transparent", "isDeleted": i > 0}))
		}
		update, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
		doc.Destroy()
		require.NoError(t, err)
		require.InDelta(t, size, len(update), 128<<10)
		var board uuid.UUID
		require.NoError(t, native.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Large board',NULL,NULL,$2,'excalidraw'),'excalidraw','standalone')
 RETURNING id`, native.space, native.actor).Scan(&board))
		_, err = deps.Checkpoint.SaveCheckpoint(ctx, persistence.SaveCheckpointRequest{
			DocumentID: backend.DocumentID(board.String()), Encoding: persistence.EncodingV2, Update: update,
		})
		require.NoError(t, err)
		boards[board] = len(update) <= native.cfg.Limits.MaxDocBytes
	}
	core, logs := observer.New(zap.InfoLevel)
	mounted, err := New(ctx, native.cfg, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(mounted.Close)
	require.Eventually(t, func() bool {
		return logs.FilterMessage("collaboration preview recovery completed").Len() == 1
	}, 30*time.Second, 50*time.Millisecond)
	peer := httptest.NewServer(mounted.MemoHandler)
	t.Cleanup(peer.Close)
	for board, within := range boards {
		var preview *uuid.UUID
		require.NoError(t, native.pool.QueryRow(ctx, `SELECT preview_file_id FROM document WHERE id=$1`, board).Scan(&preview))
		response, err := peer.Client().Get(peer.URL + "/internal/whiteboards/" + board.String() + "/search-text")
		require.NoError(t, err)
		text, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		if !within {
			require.Nil(t, preview)
			require.Equal(t, http.StatusBadGateway, response.StatusCode)
			continue
		}
		require.NotNil(t, preview)
		_, err = png.Decode(strings.NewReader(readNativeTestFile(t, native.fileAddress, *preview)))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.Equal(t, "large board marker", string(text))
	}
}

func checkNativeWhiteboardPreviewSettings(t *testing.T) {
	native := newNativeCollaborationFixture(t)
	ctx := t.Context()
	core, logs := observer.New(zap.InfoLevel)
	mounted, err := New(ctx, native.cfg, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(mounted.Close)
	require.Eventually(t, func() bool { // startup recovery must not attach a preview of its own during the test
		return logs.FilterMessage("collaboration preview recovery completed").Len() == 1
	}, 5*time.Second, 20*time.Millisecond)
	peer := httptest.NewServer(mounted.MemoHandler)
	t.Cleanup(peer.Close)
	deps, cleanup, err := buildDeps(ctx, native.cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(cleanup)

	doc := ycrdt.NewDoc("colored-board")
	defer doc.Destroy()
	for i, c := range []struct {
		id, color string
		x         float64
	}{{"left", "#ff0000", 0}, {"right", "#0000ff", 300}} {
		elem := ycrdt.NewYMap(nil)
		doc.GetMap("elements").Set(c.id, elem)
		for key, value := range map[string]any{
			"id": c.id, "index": []string{"a0", "a1"}[i], "type": "rectangle", "x": c.x, "y": 0.,
			"width": 200., "height": 200., "opacity": 100., "strokeWidth": 1., "strokeStyle": "solid",
			"fillStyle": "solid", "strokeColor": c.color, "backgroundColor": c.color,
		} {
			elem.Set(key, value)
		}
	}
	save := func() {
		t.Helper()
		content, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
		require.NoError(t, err)
		_, err = deps.Checkpoint.SaveCheckpoint(ctx, persistence.SaveCheckpointRequest{
			DocumentID: backend.DocumentID(native.board.String()), Encoding: persistence.EncodingV2, Update: content,
		})
		require.NoError(t, err)
	}
	var file, previous uuid.UUID
	set := func(settings string) { // as Core's updateDocument: store the settings and detach the preview
		t.Helper()
		_, err := native.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
SELECT $1,id,$2,$3 FROM attribute_type WHERE namespace='core' AND name='preview_settings'
ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=excluded.value`, native.board, settings, native.actor)
		require.NoError(t, err)
		_, err = native.pool.Exec(ctx, `UPDATE document SET preview_file_id=NULL WHERE id=$1`, native.board)
		require.NoError(t, err)
		previous, file = file, uuid.Nil
	}
	offer := func() { // Core's settings-change offer
		t.Helper()
		response, err := peer.Client().Post(peer.URL+"/internal/documents/"+native.board.String()+"/missing-preview", "", nil)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusAccepted, response.StatusCode)
	}
	center := func() color.NRGBA {
		t.Helper()
		var current *uuid.UUID
		require.NoError(t, native.pool.QueryRow(ctx, `SELECT preview_file_id FROM document WHERE id=$1`, native.board).Scan(&current))
		if current == nil {
			return color.NRGBA{}
		}
		if file != uuid.Nil {
			require.Equal(t, file, *current, "content saves keep the preview's file id")
		} else {
			require.NotEqual(t, previous, *current, "a settings change draws a new preview file")
		}
		file = *current
		img, err := png.Decode(strings.NewReader(readNativeTestFile(t, native.fileAddress, file)))
		require.NoError(t, err)
		return color.NRGBAModel.Convert(img.At(900, 360)).(color.NRGBA)
	}
	shows := func(want color.NRGBA) {
		t.Helper()
		require.Eventually(t, func() bool { return center() == want }, 5*time.Second, 25*time.Millisecond)
	}
	boardSocket := httptest.NewServer(mounted.Handler)
	t.Cleanup(boardSocket.Close)
	edit := func(element, nextColor string) {
		t.Helper()
		elem := doc.GetMap("elements").Get(element).(*ycrdt.YMap)
		elem.Set("backgroundColor", nextColor)
		elem.Set("strokeColor", nextColor)
		update, err := ycrdt.EncodeStateAsUpdate(doc, nil)
		require.NoError(t, err)
		url := "ws" + strings.TrimPrefix(boardSocket.URL, "http") + "/collab/" + native.board.String() + "?type=whiteboard"
		conn, response, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{
			"X-Alkemio-Actor-Id": {native.actor.String()},
		}})
		if response != nil && response.Body != nil {
			require.NoError(t, response.Body.Close())
		}
		require.NoError(t, err)
		defer func() { _ = conn.CloseNow() }()
		var before int
		require.NoError(t, native.pool.QueryRow(ctx, `SELECT content_version FROM document WHERE id=$1`, native.board).Scan(&before))
		require.NoError(t, conn.Write(ctx, websocket.MessageBinary, protocol.EncodeUpdate(update)))
		require.Eventually(t, func() bool {
			var version int
			return native.pool.QueryRow(ctx, `SELECT content_version FROM document WHERE id=$1`, native.board).Scan(&version) == nil && version > before
		}, 5*time.Second, 25*time.Millisecond)
		require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
		require.Eventually(t, func() bool { return mounted.Manager.RoomCount() == 0 }, 5*time.Second, 25*time.Millisecond)
	}

	red, green, blue, magenta := color.NRGBA{R: 255, A: 255}, color.NRGBA{G: 255, A: 255}, color.NRGBA{B: 255, A: 255}, color.NRGBA{R: 255, B: 255, A: 255}
	save()
	// Custom crops the left square, on the settings offer and on every save.
	set(`{"mode":"custom","coordinates":{"x":35,"y":30,"width":150,"height":60}}`)
	offer()
	shows(red)
	edit("left", "#00ff00")
	require.Equal(t, green, center())

	// Fixed draws the right square on the settings change, then keeps its image across content saves.
	set(`{"mode":"fixed","coordinates":{"x":350,"y":30,"width":150,"height":60}}`)
	offer()
	shows(blue)
	edit("right", "#ffff00")
	require.Equal(t, blue, center())

	// A lost offer: the next save draws the fixed preview, because none exists.
	set(`{"mode":"fixed","coordinates":{"x":35,"y":30,"width":150,"height":60}}`)
	edit("left", "#ff00ff")
	require.Equal(t, magenta, center())
}

func checkNativeInitialPreviews(t *testing.T) {
	native := newNativeCollaborationFixture(t)
	ctx := t.Context()
	core, logs := observer.New(zap.InfoLevel)
	mounted, err := New(ctx, native.cfg, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(mounted.Close)
	require.Eventually(t, func() bool {
		return logs.FilterMessage("collaboration preview recovery completed").Len() == 1
	}, 5*time.Second, 20*time.Millisecond)
	peer := httptest.NewServer(mounted.MemoHandler)
	t.Cleanup(peer.Close)
	response, err := peer.Client().Post(peer.URL+"/internal/memos/initial-state", "text/markdown", strings.NewReader("# First draft\n\n<strong>Ready</strong>"))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	update, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	emptyBoard := ycrdt.NewDoc("blank")
	defer emptyBoard.Destroy()
	emptyBoard.GetMap("elements")
	board, err := ycrdt.EncodeStateAsUpdateV2(emptyBoard, nil)
	require.NoError(t, err)
	deps, cleanup, err := buildDeps(ctx, native.cfg, zap.NewNop())
	require.NoError(t, err)
	defer cleanup()
	for id, content := range map[uuid.UUID][]byte{native.document: update, native.board: board} {
		_, err := deps.Checkpoint.SaveCheckpoint(ctx, persistence.SaveCheckpointRequest{
			DocumentID: backend.DocumentID(id.String()), Encoding: persistence.EncodingV2, Update: content,
		})
		require.NoError(t, err)
	}
	for _, id := range []uuid.UUID{native.document, native.board} {
		response, err := peer.Client().Post(peer.URL+"/internal/documents/"+id.String()+"/missing-preview", "", nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, response.StatusCode)
		require.NoError(t, response.Body.Close())
		var preview uuid.UUID
		require.Eventually(t, func() bool {
			return native.pool.QueryRow(ctx, `SELECT preview_file_id FROM document WHERE id=$1`, id).Scan(&preview) == nil && preview != uuid.Nil
		}, 5*time.Second, 25*time.Millisecond)
		bytes := readNativeTestFile(t, native.fileAddress, preview)
		if id == native.document {
			require.Contains(t, bytes, "# First draft")
			require.Contains(t, bytes, "**Ready**")
		} else {
			_, err := png.Decode(strings.NewReader(bytes))
			require.NoError(t, err)
		}
	}
	require.Zero(t, mounted.Manager.RoomCount())
	public := httptest.NewServer(mounted.Handler)
	t.Cleanup(public.Close)
	socket, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(public.URL, "http")+"/collab/"+native.document.String()+"?type=memo",
		&websocket.DialOptions{HTTPHeader: http.Header{"X-Alkemio-Actor-Id": {native.actor.String()}}})
	require.NoError(t, err)
	var before int
	require.NoError(t, native.pool.QueryRow(ctx, `SELECT content_version FROM document WHERE id=$1`, native.document).Scan(&before))
	edit := ycrdt.NewDoc("editor")
	defer edit.Destroy()
	paragraph, text := ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlText()
	edit.GetXMLFragment("default").Push(ycrdt.ArrayAny{paragraph})
	paragraph.Push(ycrdt.ArrayAny{text})
	text.Insert(0, "Editor addition", ycrdt.Object{})
	change, err := ycrdt.EncodeStateAsUpdate(edit, nil)
	require.NoError(t, err)
	require.NoError(t, socket.Write(ctx, websocket.MessageBinary, protocol.EncodeUpdate(change)))
	require.Eventually(t, func() bool {
		var version int
		return native.pool.QueryRow(ctx, `SELECT content_version FROM document WHERE id=$1`, native.document).Scan(&version) == nil && version > before
	}, 5*time.Second, 30*time.Millisecond)
	require.NoError(t, socket.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool {
		var id uuid.UUID
		if native.pool.QueryRow(ctx, `SELECT preview_file_id FROM document WHERE id=$1`, native.document).Scan(&id) != nil {
			return false
		}
		preview := readNativeTestFile(t, native.fileAddress, id)
		return mounted.Manager.RoomCount() == 0 && strings.Contains(preview, "**Ready**") && strings.Contains(preview, "Editor addition")
	}, 5*time.Second, 50*time.Millisecond)
}

func checkNativeLiveRooms(t *testing.T) {
	native := newNativeCollaborationFixture(t)
	pool, cfg, fileAddress := native.pool, native.cfg, native.fileAddress
	actor, document, board := native.actor, native.document, native.board
	ctx := t.Context()
	brokerURL := cfg.NATSURL
	coreLog, logs := observer.New(zap.ErrorLevel)
	collab, err := New(ctx, cfg, zap.New(coreLog))
	require.NoError(t, err)
	t.Cleanup(collab.Close)
	server := httptest.NewServer(collab.Handler)
	t.Cleanup(server.Close)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/collab/" + document.String() + "?type=memo"
	header := http.Header{"X-Alkemio-Actor-Id": {actor.String()}}

	storage, err := fileservice.NewPreviewFiles(fileservice.Config{BaseURL: "http://" + fileAddress, Actor: actor})
	require.NoError(t, err)
	var imageBody bytes.Buffer
	fixture := image.NewRGBA(image.Rect(0, 0, 2, 2))
	fixture.Set(0, 0, color.RGBA{R: 255, A: 255})
	require.NoError(t, png.Encode(&imageBody, fixture))
	assets := map[uuid.UUID]uuid.UUID{}
	for _, owner := range []uuid.UUID{document, board} {
		var bucket uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket($1)`, owner).Scan(&bucket))
		asset, err := storage.CreatePreview(ctx, bucket, "image/png", imageBody.Bytes())
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE file SET attachment_state='attached',owner_entity_id=$1 WHERE id=$2`, owner, asset)
		require.NoError(t, err)
		assets[owner] = asset
	}
	oldImageURL := "https://old.fixture/api/private/rest/storage/document/" + assets[document].String()

	var content, preview uuid.UUID
	for i, input := range []string{"first memo", "second edit"} {
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header})
		require.NoError(t, err)
		doc := ycrdt.NewDoc("client")
		paragraph, text := ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlText()
		doc.GetXMLFragment("default").Push(ycrdt.ArrayAny{paragraph})
		paragraph.Push(ycrdt.ArrayAny{text})
		text.Insert(0, input, ycrdt.Object{})
		if i == 0 {
			legacyImage := ycrdt.NewYXmlElement("image")
			paragraph.Push(ycrdt.ArrayAny{legacyImage})
			legacyImage.SetAttribute("src", oldImageURL)
		}
		update, err := ycrdt.EncodeStateAsUpdate(doc, nil)
		doc.Destroy()
		require.NoError(t, err)
		require.NoError(t, conn.Write(ctx, websocket.MessageBinary, protocol.EncodeUpdate(update)))
		require.Eventually(t, func() bool {
			var version int
			return pool.QueryRow(ctx, `SELECT content_version FROM document WHERE id=$1`, document).Scan(&version) == nil && version > i
		}, 10*time.Second, 30*time.Millisecond, "save must update the Core document row")
		require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
		require.Eventually(t, func() bool { return collab.Manager.RoomCount() == 0 }, 5*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			var nowContent, nowPreview uuid.UUID
			err := pool.QueryRow(ctx, `SELECT content_file_id,preview_file_id FROM document WHERE id=$1`, document).Scan(&nowContent, &nowPreview)
			if err != nil || nowPreview == uuid.Nil {
				return false
			}
			data := readNativeTestFile(t, fileAddress, nowPreview)
			if !strings.Contains(data, input) || !strings.Contains(data, oldImageURL) {
				return false
			}
			var kept bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)`,
				document, assets[document]).Scan(&kept); err != nil || !kept {
				return false
			}
			if i == 0 {
				content, preview = nowContent, nowPreview
			}
			return nowContent == content && nowPreview == preview
		}, 2*time.Second, 200*time.Millisecond, "preview follows the save at a stable file ID")
	}

	asset := assets[board]
	scene := ycrdt.NewDoc("whiteboard")
	defer scene.Destroy()
	scene.GetMap("files").Set("asset", asset.String())
	element := ycrdt.NewYMap(nil)
	scene.GetMap("elements").Set("image", element)
	for k, v := range map[string]any{
		"id": "image", "index": "a0", "type": "image", "fileId": "asset", "width": 100., "height": 80.,
		"opacity": 100., "scale": ycrdt.ArrayAny{1., 1.}, "strokeColor": "transparent", "backgroundColor": "transparent",
	} {
		element.Set(k, v)
	}
	boardURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/collab/" + board.String() + "?type=whiteboard"
	var boardPreview uuid.UUID
	for i := range 2 {
		if i == 1 {
			element.Set("isDeleted", true)
		}
		socket, _, err := websocket.Dial(ctx, boardURL, &websocket.DialOptions{HTTPHeader: header})
		require.NoError(t, err)
		update, err := ycrdt.EncodeStateAsUpdate(scene, nil)
		require.NoError(t, err)
		require.NoError(t, socket.Write(ctx, websocket.MessageBinary, protocol.EncodeUpdate(update)))
		require.Eventually(t, func() bool {
			var version int
			return pool.QueryRow(ctx, `SELECT content_version FROM document WHERE id=$1`, board).Scan(&version) == nil && version > i
		}, 5*time.Second, 30*time.Millisecond)
		if i == 1 {
			var exists bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)`, board, asset).Scan(&exists))
			require.True(t, exists, "mid-session saves preserve file references")
		}
		require.NoError(t, socket.Close(websocket.StatusNormalClosure, ""))
		require.Eventually(t, func() bool { return collab.Manager.RoomCount() == 0 }, 5*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			var id uuid.UUID
			var stillOwned bool
			if err := pool.QueryRow(ctx, `SELECT preview_file_id, EXISTS(SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)
    FROM document WHERE id=$1`, board, asset).Scan(&id, &stillOwned); err != nil || id == uuid.Nil || stillOwned != (i == 0) {
				return false
			}
			if i == 1 {
				return id == boardPreview
			}
			data := readNativeTestFile(t, fileAddress, id)
			image, err := png.DecodeConfig(strings.NewReader(data))
			if err != nil || image.Width != 1800 || image.Height != 720 {
				return false
			}
			boardPreview = id
			return true
		}, 5*time.Second, 50*time.Millisecond, "final close renders the PNG and retires only the removed asset")
	}

	broker, err := natsadapter.Connect(ctx, brokerURL, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = broker.Close(context.WithoutCancel(ctx)) })
	assertDeletion := func(id uuid.UUID, socketURL string) {
		conn, _, err := websocket.Dial(ctx, socketURL, &websocket.DialOptions{HTTPHeader: header})
		require.NoError(t, err)
		defer conn.CloseNow()
		// The participant frame arrives after this socket has joined and been activated.
		joinCtx, cancelJoin := context.WithTimeout(ctx, 5*time.Second)
		defer cancelJoin()
		require.Equal(t, 1, readNativeControl(t, joinCtx, conn, model.ControlRoomUserChange).Users)
		require.NoError(t, broker.Publish(ctx, app.OutboxMessage{
			ID: time.Now().UnixNano(), Kind: "document.deleted.v1", AggregateID: id,
			CreatedAt: time.Now(), Payload: json.RawMessage(`{"document_id":"` + id.String() + `"}`),
		}))
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		require.Equal(t, model.CodeDocumentDeleted, readNativeControl(t, readCtx, conn, model.ControlSessionEnd).Code)
		_, _, err = conn.Read(readCtx)
		require.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err), "%v", err)
	}
	assertDeletion(document, wsURL)
	require.Eventually(t, func() bool { return collab.Manager.RoomCount() == 0 }, 2*time.Second, 20*time.Millisecond)

	nc, err := natsgo.Connect(brokerURL)
	require.NoError(t, err)
	defer nc.Close()
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	stream, err := js.Stream(ctx, natsadapter.StreamName)
	require.NoError(t, err)
	listDeletionConsumers := func() []string {
		var names []string
		consumers := stream.ListConsumers(ctx)
		for info := range consumers.Info() {
			if info.Config.FilterSubject == "alkemio.document.deleted.v1.*" {
				names = append(names, info.Name)
			}
		}
		require.NoError(t, consumers.Err())
		return names
	}
	original := listDeletionConsumers()
	require.Len(t, original, 1)
	require.NoError(t, stream.DeleteConsumer(ctx, original[0]))
	require.Eventually(t, func() bool {
		names := listDeletionConsumers()
		return len(names) == 1 && names[0] != original[0]
	}, 5*time.Second, 50*time.Millisecond, "collaboration should replace its deleted JetStream consumer")
	reported := logs.FilterMessage("document deletion subscription failed").All()
	require.NotEmpty(t, reported)
	require.Contains(t, reported[0].ContextMap()["error"], jetstream.ErrConsumerDeleted.Error())
	assertDeletion(board, boardURL)
	collab.Close()
}

func checkNativeStartupPreviews(t *testing.T) {
	fixture := newNativeCollaborationFixture(t)
	pool, cfg, fileAddress := fixture.pool, fixture.cfg, fixture.fileAddress
	parent, actor, existing := fixture.space, fixture.actor, fixture.document
	ctx := t.Context()
	deps, cleanup, err := buildDeps(ctx, cfg, zap.NewNop())
	require.NoError(t, err)
	defer cleanup()
	newDocument := func(kind string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Imported preview',NULL,NULL,$2,$3),$3,'standalone') RETURNING id`, parent, actor, kind).Scan(&id))
		return id
	}
	checkpoint := func(id uuid.UUID, update []byte) {
		_, err := deps.Checkpoint.SaveCheckpoint(ctx, persistence.SaveCheckpointRequest{
			DocumentID: backend.DocumentID(id.String()), Encoding: persistence.EncodingV2, Update: update,
		})
		require.NoError(t, err)
	}
	plant := func(kind string, update []byte) uuid.UUID {
		id := newDocument(kind)
		checkpoint(id, update)
		return id
	}
	checkpointPath := func(id uuid.UUID) string {
		var file uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT content_file_id FROM document WHERE id=$1`, id).Scan(&file))
		return "/internal/file/" + file.String() + "/content"
	}
	memoSnapshot := func(content string) []byte {
		scratch := ycrdt.NewDoc("imported")
		defer scratch.Destroy()
		paragraph := ycrdt.NewYXmlElement("paragraph")
		text := ycrdt.NewYXmlText()
		scratch.GetXMLFragment("default").Push(ycrdt.ArrayAny{paragraph})
		paragraph.Push(ycrdt.ArrayAny{text})
		text.Insert(0, content, ycrdt.Object{})
		update, err := ycrdt.EncodeStateAsUpdateV2(scratch, nil)
		require.NoError(t, err)
		return update
	}
	failed := newDocument("excalidraw")
	storage, err := fileservice.NewPreviewFiles(fileservice.Config{BaseURL: cfg.FileService.BaseURL, Actor: actor})
	require.NoError(t, err)
	var imageBody bytes.Buffer
	require.NoError(t, png.Encode(&imageBody, image.NewRGBA(image.Rect(0, 0, 3, 3))))
	asset, err := storage.CreatePreview(ctx, failed, "image/png", imageBody.Bytes())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE file SET attachment_state='attached',owner_entity_id=$1 WHERE id=$2`, failed, asset)
	require.NoError(t, err)
	var assetHash string
	require.NoError(t, pool.QueryRow(ctx, `SELECT encode(content_hash,'hex') FROM file WHERE id=$1`, asset).Scan(&assetHash))
	broken := ycrdt.NewDoc("imported-missing-asset")
	defer broken.Destroy()
	broken.GetMap("files").Set("asset", asset.String())
	broken.GetMap("elements").Set("image", ycrdt.NewYMap(map[string]any{
		"id": "image", "index": "a0", "type": "image", "fileId": "asset", "width": 64., "height": 48.,
		"opacity": 100., "strokeColor": "transparent", "backgroundColor": "transparent",
	}))
	badUpdate, err := ycrdt.EncodeStateAsUpdateV2(broken, nil)
	require.NoError(t, err)
	checkpoint(failed, badUpdate)
	update := memoSnapshot("Imported memo")
	unreadable := plant("richtext", update)
	unreadablePath := checkpointPath(unreadable)
	memo, whiteboard := plant("richtext", update), plant("excalidraw", update)
	winner := plant("richtext", update)
	winnerFile, err := storage.CreatePreview(ctx, winner, "text/plain", []byte("Already published by another worker"))
	require.NoError(t, err)
	lateWinner := plant("richtext", update)
	lateWinnerFile, err := storage.CreatePreview(ctx, lateWinner, "text/plain", []byte("Published during the source read"))
	require.NoError(t, err)
	lateWinnerPath := checkpointPath(lateWinner)
	attachWinner := func(id, file uuid.UUID) {
		meta, err := deps.Metadata.Load(ctx, model.DocumentID(id.String()))
		require.NoError(t, err)
		require.NoError(t, deps.PreviewMetadata.AttachPreview(ctx, id, file, meta, sha256.Sum256(update)))
	}
	checkpoint(existing, update)
	existingFile, err := storage.CreatePreview(ctx, existing, "text/plain", []byte("Existing preview"))
	require.NoError(t, err)
	attachWinner(existing, existingFile)
	raceUpdate := memoSnapshot("Racing memo")
	stale := plant("richtext", raceUpdate)
	stalePath := checkpointPath(stale)
	raced := plant("richtext", raceUpdate)
	var racedBucket uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket($1)`, raced).Scan(&racedBucket))
	preview := func(id uuid.UUID) (uuid.UUID, int, time.Time) {
		var file uuid.UUID
		var uses int
		var changed time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.preview_file_id,
 (SELECT count(*) FROM file f WHERE f.id=d.preview_file_id AND f.owner_entity_id=d.id),d.updated_at
 FROM document d WHERE d.id=$1`, id).Scan(&file, &uses, &changed))
		return file, uses, changed
	}
	old, _, oldTime := preview(existing)
	upstream, err := url.Parse(cfg.FileService.BaseURL)
	require.NoError(t, err)
	forward := httputil.NewSingleHostReverseProxy(upstream)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	forward.Transport = &http.Transport{Protocols: protocols}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	creating, allowCreate := make(chan struct{}), make(chan struct{})
	reloading, allowReload := make(chan struct{}), make(chan struct{})
	readingWinner, allowWinner := make(chan struct{}), make(chan struct{})
	var staleReads atomic.Int32
	var winnerReads atomic.Int32
	gate := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == unreadablePath {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == stalePath && staleReads.Add(1) == 2 {
			close(reloading)
			select {
			case <-allowReload:
			case <-r.Context().Done():
				return
			}
		}
		if r.URL.Path == lateWinnerPath && winnerReads.Add(1) == 1 {
			close(readingWinner)
			select {
			case <-allowWinner:
			case <-r.Context().Done():
				return
			}
		}
		if r.Method == http.MethodPost && r.URL.Path == "/internal/file" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(racedBucket.String())) {
				close(creating)
				select {
				case <-allowCreate:
				case <-r.Context().Done():
					return
				}
			}
		}
		if r.URL.Path != "/internal/blob/"+assetHash+"/content" {
			forward.ServeHTTP(w, r)
			return
		}
		close(entered)
		defer close(finished)
		select {
		case <-release:
			w.WriteHeader(http.StatusBadGateway)
		case <-r.Context().Done():
		}
	}))
	gate.Config.Protocols = protocols
	gate.Start()
	defer gate.Close()
	proxied := *cfg
	proxied.FileService.BaseURL = gate.URL
	waitFor := func(signal <-chan struct{}, stage string) {
		t.Helper()
		select {
		case <-signal:
		case <-time.After(5 * time.Second):
			t.Fatalf("startup did not reach %s", stage)
		}
	}
	start := func(first bool) *observer.ObservedLogs {
		core, logs := observer.New(zap.InfoLevel)
		mounted, err := New(ctx, &proxied, zap.New(core))
		require.NoError(t, err)
		defer mounted.Close()
		server := httptest.NewServer(mounted.Handler)
		defer server.Close()
		if first {
			waitFor(entered, "the whiteboard renderer's asset read")
		}
		response, err := http.Get(server.URL + "/healthz")
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)
		if first {
			select {
			case <-finished:
				t.Fatal("the asset read ended before Collaboration served health")
			default:
			}
			attachWinner(winner, winnerFile)
			close(release)
			waitFor(readingWinner, "the competing preview's initial source read")
			attachWinner(lateWinner, lateWinnerFile)
			close(allowWinner)
			waitFor(reloading, "the preview source recheck")
			checkpoint(stale, update)
			close(allowReload)
			waitFor(creating, "the racing preview create")
			checkpoint(raced, update)
			close(allowCreate)
		}
		require.Eventually(t, func() bool {
			return logs.FilterMessage("collaboration preview recovery completed").Len() == 1
		}, 5*time.Second, 20*time.Millisecond)
		return logs
	}
	logs := start(true)
	for message, id := range map[string]uuid.UUID{
		"render collaboration preview": failed, "load collaboration preview source": unreadable,
		"verify collaboration preview source": stale,
	} {
		entries := logs.FilterMessage(message).All()
		require.Len(t, entries, 1)
		require.Equal(t, id.String(), entries[0].ContextMap()["document_id"])
		require.NotEmpty(t, entries[0].ContextMap()["error"])
	}
	conflicts := logs.FilterMessage("publish collaboration preview").All()
	require.Len(t, conflicts, 1)
	require.Equal(t, raced.String(), conflicts[0].ContextMap()["document_id"])
	var racingPreview *uuid.UUID
	var staged bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT preview_file_id, EXISTS(
 SELECT FROM file f WHERE f.bucket_id=d.id AND f.name='collaboration-preview.md' AND f.attachment_state='never'
 AND f.owner_entity_id IS NULL)
 FROM document d WHERE d.id=$1`, raced).Scan(&racingPreview, &staged))
	require.Nil(t, racingPreview)
	require.True(t, staged, "a raced preview remains reclaimable as a never-attached File row")
	memoFile, uses, memoTime := preview(memo)
	require.Equal(t, 1, uses)
	require.Contains(t, readNativeTestFile(t, fileAddress, memoFile), "Imported memo")
	boardFile, uses, boardTime := preview(whiteboard)
	require.Equal(t, 1, uses)
	_, err = png.Decode(strings.NewReader(readNativeTestFile(t, fileAddress, boardFile)))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=NULL WHERE id=ANY($1)`, []uuid.UUID{failed, unreadable, stale, raced})
	require.NoError(t, err)
	second := start(false).FilterMessage("collaboration preview recovery completed").All()
	require.EqualValues(t, 0, second[0].ContextMap()["candidates"])
	for _, want := range []struct {
		doc, file uuid.UUID
		changed   time.Time
	}{{memo, memoFile, memoTime}, {whiteboard, boardFile, boardTime}, {existing, old, oldTime}} {
		id, uses, changed := preview(want.doc)
		require.Equal(t, want.file, id)
		require.Equal(t, 1, uses)
		require.Equal(t, want.changed, changed)
	}
	winningFile, uses, _ := preview(winner)
	require.Equal(t, winnerFile, winningFile)
	require.Equal(t, 1, uses)
	require.Equal(t, "Already published by another worker", readNativeTestFile(t, fileAddress, winnerFile))
	winningFile, uses, _ = preview(lateWinner)
	require.Equal(t, lateWinnerFile, winningFile)
	require.Equal(t, 1, uses)
	require.Equal(t, "Published during the source read", readNativeTestFile(t, fileAddress, lateWinnerFile))
	require.Error(t, deps.PreviewMetadata.AttachPreview(ctx, lateWinner, lateWinnerFile, model.Metadata{}, sha256.Sum256(update)))
	stop, cancel := context.WithCancel(ctx)
	cancel()
	stoppedCore, stoppedLogs := observer.New(zap.ErrorLevel)
	service.RecoverPreviews(stop, deps, cfg.Limits.MaxDocBytes, []uuid.UUID{memo, whiteboard}, zap.New(stoppedCore))
	require.Empty(t, stoppedLogs.All(), "shutdown must skip queued preview work")

	_, err = pool.Exec(ctx, `ALTER TABLE document RENAME COLUMN preview_file_id TO unavailable_preview_id`)
	require.NoError(t, err)
	core, logs := observer.New(zap.ErrorLevel)
	mounted, err := New(ctx, &proxied, zap.New(core))
	require.NoError(t, err)
	defer mounted.Close()
	server := httptest.NewServer(mounted.Handler)
	defer server.Close()
	response, err := http.Get(server.URL + "/healthz")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Eventually(t, func() bool {
		return logs.FilterMessage("list missing collaboration previews").Len() == 1
	}, 5*time.Second, 20*time.Millisecond)
}

func readNativeControl(t *testing.T, ctx context.Context, conn *websocket.Conn, kind model.ControlKind) model.ControlMessage {
	t.Helper()
	for {
		typ, frame, err := conn.Read(ctx)
		require.NoError(t, err, "waiting for %s", kind)
		if typ != websocket.MessageBinary {
			continue
		}
		msgType, payload, err := protocol.ReadMessage(bytes.NewBuffer(frame))
		require.NoError(t, err)
		if model.WireMessageType(msgType) != model.WireControl {
			continue
		}
		var control model.ControlMessage
		require.NoError(t, json.Unmarshal(payload, &control))
		if control.Kind == kind {
			return control
		}
	}
}

func testAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	return listener.Addr().String()
}

func readNativeTestFile(t *testing.T, address string, id uuid.UUID) string {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Protocols: protocols}}
	defer client.CloseIdleConnections()
	res, err := client.Get("http://" + address + "/internal/file/" + id.String() + "/content")
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || err != nil {
		return ""
	}
	return string(data)
}
