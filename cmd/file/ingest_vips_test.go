//go:build vips

package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/image/bmp"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/storage"
)

func TestTrustedVerbatimImageKeepsBytesAndMeasuresDimensions(t *testing.T) {
	pool := testkitPool(t)
	bucket := uploadingUser(t, pool)
	t.Setenv("IMAGE_PIXEL_BUDGET", "60")
	startFileContainer(t, pool, t.TempDir())
	base := "http://" + os.Getenv("FILE_INTERNAL_ADDRESS")
	client := h2cClient()

	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewNRGBA(image.Rect(0, 0, 7, 5))))
	upload := func() uuid.UUID {
		t.Helper()
		var envelope bytes.Buffer
		form := multipart.NewWriter(&envelope)
		for name, value := range map[string]string{"storageBucketId": bucket.String(), "displayName": "picture.png", "skipImageProcessing": "true"} {
			require.NoError(t, form.WriteField(name, value))
		}
		part, err := form.CreateFormFile("file", "picture.png")
		require.NoError(t, err)
		_, err = part.Write(pngBytes.Bytes())
		require.NoError(t, err)
		require.NoError(t, form.Close())
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/internal/file", &envelope) //nolint:gosec // URL uses the mounted test listener.
		require.NoError(t, err)
		req.Header.Set("Content-Type", form.FormDataContentType())
		resp, err := client.Do(req) //nolint:gosec // mounted test server
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		var result struct {
			ID     uuid.UUID `json:"id"`
			Width  int       `json:"imageWidth"`
			Height int       `json:"imageHeight"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		require.Equal(t, 7, result.Width)
		require.Equal(t, 5, result.Height)
		return result.ID
	}

	id := upload()
	_, err := pool.Exec(t.Context(), `UPDATE file SET content_metadata=content_metadata-'imageWidth'-'imageHeight' WHERE id=$1`, id)
	require.NoError(t, err)
	sameBytes := upload()
	require.NotEqual(t, id, sameBytes)

	var width, height int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (content_metadata->>'imageWidth')::int,(content_metadata->>'imageHeight')::int FROM file WHERE id=$1`, sameBytes).Scan(&width, &height))
	require.Equal(t, []int{7, 5}, []int{width, height})
	var unchanged bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT NOT (content_metadata ?| ARRAY['imageWidth','imageHeight']) FROM file WHERE id=$1`, id).Scan(&unchanged))
	require.True(t, unchanged, "creating a separate file does not rewrite the existing row's metadata")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/internal/file/"+id.String()+"/content", nil) //nolint:gosec // URL uses the mounted test listener.
	require.NoError(t, err)
	resp, err := client.Do(req) //nolint:gosec // mounted test server
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	readback, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, pngBytes.Bytes(), readback)

	// Raw replacement keeps the file's identity and reports the new measured dimensions.
	var resized bytes.Buffer
	require.NoError(t, png.Encode(&resized, image.NewNRGBA(image.Rect(0, 0, 8, 6))))
	put := func(image io.Reader, status int, responseContains ...string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, base+"/internal/file/"+id.String()+"/content", image) //nolint:gosec // URL uses the mounted test listener.
		require.NoError(t, err)
		reply, err := client.Do(req) //nolint:gosec // mounted test server
		require.NoError(t, err)
		defer func() { require.NoError(t, reply.Body.Close()) }()
		data, err := io.ReadAll(reply.Body)
		require.NoError(t, err)
		require.Equal(t, status, reply.StatusCode, string(data))
		for _, expected := range responseContains {
			require.Contains(t, string(data), expected)
		}
	}
	put(&resized, http.StatusOK, `"imageWidth":8`, `"imageHeight":6`)
	var tooLarge bytes.Buffer
	require.NoError(t, png.Encode(&tooLarge, image.NewNRGBA(image.Rect(0, 0, 9, 7))))
	put(&tooLarge, http.StatusUnprocessableEntity, `"code":"PIXEL_BUDGET_EXCEEDED"`)
	put(bytes.NewReader(pngBytes.Bytes()[:24]), http.StatusUnprocessableEntity, "image processing failed")
}

// avifFixture is a synthetic 2600x1500 RGBA gradient, larger than every size level (#245).
//
//go:embed testdata/avif-2600x1500-alpha.avif
var avifFixture []byte

func TestFileImageDownscaleUsesTheOrdinaryReadAndCache(t *testing.T) {
	pool := testkitPool(t)
	actor := uploadingUser(t, pool)
	root, cache := t.TempDir(), t.TempDir()
	port := fileContainerEnv(t, pool, root, cache)
	internalListen := freeAddress(t)
	t.Setenv("FILE_INTERNAL_ADDRESS", internalListen)
	var denied atomic.Bool
	core := startCore(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"allowed": !denied.Load()})
	}))
	t.Setenv("CORE_INTERNAL_URL", "http://"+core)
	base := serveFileTestContainer(t, port)
	seed := func(content []byte, mime string) (string, string) {
		t.Helper()
		hash := sha256.Sum256(content)
		distinctName := sha256.Sum256(append([]byte("blob path:"), content...))
		name := hex.EncodeToString(distinctName[:])
		id := uuid.New()
		_, err := pool.Exec(t.Context(), `WITH b AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash
), replica AS (INSERT INTO blob_replica(content_hash,target,state) SELECT content_hash,'upload','present' FROM b)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $4,entity_bucket($5),content_hash,$6,$3,'file',jsonb_build_object('format',$6::text,'format_version',1),$5,'attached' FROM b`,
			hash[:], name, len(content), id, actor, mime)
		require.NoError(t, err)
		path := filepath.Join(root, storage.BlobPath(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, content, 0o600))
		return base + "/api/files/" + id.String(), name
	}
	encode := func(width, height int) []byte {
		t.Helper()
		var body bytes.Buffer
		require.NoError(t, png.Encode(&body, image.NewNRGBA(image.Rect(0, 0, width, height))))
		return body.Bytes()
	}
	original := encode(1200, 800)
	address, name := seed(original, "image/png")
	code, headers, resized := fetch(t, address+"?size=small")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "image/png", headers.Get("Content-Type"))
	require.Contains(t, headers.Get("ETag"), "-small")
	revalidate, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"?size=small", nil)
	require.NoError(t, err)
	revalidate.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
	revalidate.Header.Set("If-None-Match", `"different", W/`+headers.Get("ETag"))
	revalidated, _ := wopiTestResponse(t, revalidate)
	require.Equal(t, http.StatusNotModified, revalidated)
	status, _, counters := fetch(t, "http://"+internalListen+"/internal/debug/vars")
	require.Equal(t, http.StatusOK, status)
	var observed struct {
		Operations map[string]int `json:"document_operations_total"`
	}
	require.NoError(t, json.Unmarshal(counters, &observed))
	require.Equal(t, 1, observed.Operations["download"])
	require.Equal(t, 1, observed.Operations["download_not_modified"])
	result, err := png.DecodeConfig(bytes.NewReader(resized))
	require.NoError(t, err)
	require.Less(t, result.Width, 1200)
	require.LessOrEqual(t, result.Width*result.Height, 104960)
	require.InDelta(t, 1.5, float64(result.Width)/float64(result.Height), 0.01)

	disk := filepath.Join(cache, "cache", "small", storage.BlobPath(name))
	previous := time.Now().Add(-time.Minute).Truncate(time.Second)
	require.NoError(t, os.Chtimes(disk, previous, previous))
	_, _, hit := fetch(t, address+"?size=small")
	require.Equal(t, resized, hit)
	info, err := os.Stat(disk)
	require.NoError(t, err)
	require.WithinDuration(t, previous, info.ModTime(), time.Millisecond, "the hit reuses the local variant")
	_, cardHeaders, card := fetch(t, address+"?size=card")
	require.Contains(t, cardHeaders.Get("ETag"), "-card")
	cardSize, err := png.DecodeConfig(bytes.NewReader(card))
	require.NoError(t, err)
	require.LessOrEqual(t, cardSize.Width*cardSize.Height, 562500)
	require.Greater(t, cardSize.Width*cardSize.Height, 104960)
	// Screen fits 2560x1440, so a panorama keeps the full width a card budget would overshoot.
	for _, box := range []struct{ width, height, fitWidth, fitHeight int }{{5120, 200, 2560, 100}, {200, 2880, 100, 1440}} {
		boxed, boxedName := seed(encode(box.width, box.height), "image/png")
		_, boxHeaders, fitted := fetch(t, boxed+"?size=screen")
		require.Contains(t, boxHeaders.Get("ETag"), "-screen")
		fit, err := png.DecodeConfig(bytes.NewReader(fitted))
		require.NoError(t, err)
		require.Equal(t, [2]int{box.fitWidth, box.fitHeight}, [2]int{fit.Width, fit.Height})
		boxDisk := filepath.Join(cache, "cache", "screen", storage.BlobPath(boxedName))
		require.NoError(t, os.Chtimes(boxDisk, previous, previous))
		_, _, boxHit := fetch(t, boxed+"?size=screen")
		require.Equal(t, fitted, boxHit)
		boxInfo, err := os.Stat(boxDisk)
		require.NoError(t, err)
		require.WithinDuration(t, previous, boxInfo.ModTime(), time.Millisecond, "the hit reuses the local variant")
	}
	sizedImageURL := address
	alias, _ := seed(encode(1280, 800), "image/x-png")
	code, aliasHeaders, aliasBytes := fetch(t, alias+"?size=small")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "image/x-png", aliasHeaders.Get("Content-Type"))
	aliasSize, err := png.DecodeConfig(bytes.NewReader(aliasBytes))
	require.NoError(t, err)
	require.LessOrEqual(t, aliasSize.Width*aliasSize.Height, 104960)

	bitmap, err := vips.NewImageFromBuffer(original)
	require.NoError(t, err)
	jxl, _, err := bitmap.ExportJxl(vips.NewJxlExportParams())
	bitmap.Close()
	require.NoError(t, err)
	jxlAddress, _ := seed(jxl, "image/jxl")
	code, jxlHeaders, jxlBytes := fetch(t, jxlAddress+"?size=small")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "image/jxl", jxlHeaders.Get("Content-Type"))
	require.Contains(t, jxlHeaders.Get("ETag"), "-small")
	jxlVariant, err := vips.NewImageFromBuffer(jxlBytes)
	require.NoError(t, err)
	defer jxlVariant.Close()
	require.Equal(t, vips.ImageTypeJXL, jxlVariant.OriginalFormat())
	require.LessOrEqual(t, jxlVariant.Width()*jxlVariant.Height(), 104960)
	// An AVIF image's three size levels are WebP, keeping its alpha: the image's libheif decodes AVIF but has no AV1 encoder
	// (#245).
	avifAddress, _ := seed(avifFixture, "image/avif")
	for _, level := range []struct {
		name          string
		width, height int
	}{{"small", 426, 246}, {"card", 986, 569}, {"screen", 2496, 1440}} {
		code, avifHeaders, avifBytes := fetch(t, avifAddress+"?size="+level.name)
		require.Equal(t, http.StatusOK, code, level.name)
		require.Equal(t, "image/webp", avifHeaders.Get("Content-Type"), level.name)
		require.Contains(t, avifHeaders.Get("ETag"), "-"+level.name, "a cached copy, not the stored bytes")
		avifVariant, err := vips.NewImageFromBuffer(avifBytes)
		require.NoError(t, err, level.name)
		require.Equal(t, []any{vips.ImageTypeWEBP, true, level.width, level.height},
			[]any{avifVariant.OriginalFormat(), avifVariant.HasAlpha(), avifVariant.Width(), avifVariant.Height()}, level.name)
		avifVariant.Close()
	}

	for _, query := range []string{"size=large", "size=small&size=card"} {
		invalid, _, _ := fetch(t, address+"?"+query)
		require.Equal(t, http.StatusBadRequest, invalid)
	}

	small := encode(32, 32)
	address, _ = seed(small, "image/png")
	_, smallHeaders, withinSmall := fetch(t, address+"?size=small")
	require.Equal(t, small, withinSmall)
	_, originalHeaders, _ := fetch(t, address)
	require.Equal(t, originalHeaders.Get("ETag"), smallHeaders.Get("ETag"))
	_, screenHeaders, withinScreen := fetch(t, address+"?size=screen")
	require.Equal(t, small, withinScreen)
	require.Equal(t, originalHeaders.Get("ETag"), screenHeaders.Get("ETag"))
	pdf := []byte("%PDF-1.4\n% current file\n%%EOF\n")
	address, _ = seed(pdf, "application/pdf")
	_, headers, unchanged := fetch(t, address+"?size=card")
	require.Equal(t, "application/pdf", headers.Get("Content-Type"))
	require.Equal(t, pdf, unchanged)
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1200" height="800"/>`)
	address, _ = seed(svg, "image/svg+xml")
	_, _, unchanged = fetch(t, address+"?size=card")
	require.Equal(t, svg, unchanged)
	var bitmapSource bytes.Buffer
	require.NoError(t, bmp.Encode(&bitmapSource, image.NewRGBA(image.Rect(0, 0, 640, 480))))
	address, _ = seed(bitmapSource.Bytes(), "image/bmp")
	_, bitmapHeaders, _ := fetch(t, address)
	code, variantHeaders, resizedBMP := fetch(t, address+"?size=small")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "image/jpeg", variantHeaders.Get("Content-Type"))
	require.Contains(t, variantHeaders.Get("ETag"), "-small")
	require.NotEqual(t, bitmapHeaders.Get("ETag"), variantHeaders.Get("ETag"))
	bitmapSize, err := jpeg.DecodeConfig(bytes.NewReader(resizedBMP))
	require.NoError(t, err)
	require.LessOrEqual(t, bitmapSize.Width*bitmapSize.Height, 104960)
	require.InDelta(t, 4.0/3, float64(bitmapSize.Width)/float64(bitmapSize.Height), 0.01)
	_, warmHeaders, warmBMP := fetch(t, address+"?size=small")
	require.Equal(t, "image/jpeg", warmHeaders.Get("Content-Type"))
	require.Equal(t, variantHeaders.Get("ETag"), warmHeaders.Get("ETag"))
	require.Equal(t, resizedBMP, warmBMP)

	bitmapSource.Reset()
	require.NoError(t, bmp.Encode(&bitmapSource, image.NewRGBA(image.Rect(0, 0, 32, 32))))
	address, _ = seed(bitmapSource.Bytes(), "image/bmp")
	_, bitmapHeaders, _ = fetch(t, address)
	code, smallBitmapHeaders, originalBMP := fetch(t, address+"?size=small")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "image/bmp", smallBitmapHeaders.Get("Content-Type"))
	require.Equal(t, bitmapHeaders.Get("ETag"), smallBitmapHeaders.Get("ETag"))
	require.Equal(t, bitmapSource.Bytes(), originalBMP)
	denied.Store(true)
	code, _, _ = fetch(t, sizedImageURL+"?size=small")
	require.Equal(t, http.StatusForbidden, code)
}
