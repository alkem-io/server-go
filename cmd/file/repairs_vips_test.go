//go:build vips

package main

import (
	"bytes"
	"image"
	"image/png"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
)

func TestFileServiceRepairsLegacyImageDimensions(t *testing.T) {
	pool := testkitPool(t)
	owner := uploadingUser(t, pool)
	root := t.TempDir()
	port := fileContainerEnv(t, pool, root, t.TempDir())
	target, err := storage.OpenLocal(t.Context(), root)
	require.NoError(t, err)
	file := func(name, mime string, body []byte, write bool) uuid.UUID {
		t.Helper()
		return plantLegacyRepairFile(t, pool, owner, target, name, mime, body, write)
	}
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 3, 2))))
	picture := file("legacy.png", "image/png", bitmap.Bytes(), true)
	corrupt := file("corrupt.png", "image/png", []byte("a non-image previously labeled PNG"), true)
	missing := file("missing.png", "image/png", []byte("a missing image"), false)
	existing := file("already measured.png", "image/png", bitmap.Bytes(), true)
	_, err = pool.Exec(t.Context(), `UPDATE file SET content_metadata=content_metadata||'{"imageWidth":5,"imageHeight":4}' WHERE id=$1`, existing)
	require.NoError(t, err)

	dimensions := func(t *testing.T, id uuid.UUID) (width, height int, decodeFailed bool) {
		t.Helper()
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT COALESCE((content_metadata->>'imageWidth')::int,0),
 COALESCE((content_metadata->>'imageHeight')::int,0),COALESCE((content_metadata->>'_decodeFailed')::bool,false)
 FROM file WHERE id=$1`, id).Scan(&width, &height, &decodeFailed))
		return width, height, decodeFailed
	}

	t.Run("serve leaves dimensions for the sweep", func(t *testing.T) {
		startRepairServer(t, port)
		width, height, fail := dimensions(t, picture)
		require.Zero(t, width)
		require.Zero(t, height)
		require.False(t, fail)
	})
	require.Equal(t, 0, realMain(t.Context(), "sweep-dims"))
	require.Equal(t, 0, realMain(t.Context(), "sweep-dims"), "the finite sweep is repeatable")
	require.Equal(t, 1, realMain(t.Context(), "unknown-repair"))
	width, height, fail := dimensions(t, missing)
	require.Zero(t, width)
	require.Zero(t, height)
	require.False(t, fail, "a missing object is retryable")
	width, height, fail = dimensions(t, existing)
	require.Equal(t, 5, width)
	require.Equal(t, 4, height)
	require.False(t, fail, "existing measurements are preserved")
	width, height, fail = dimensions(t, picture)
	require.Equal(t, 3, width)
	require.Equal(t, 2, height)
	require.False(t, fail)
	width, height, fail = dimensions(t, corrupt)
	require.Zero(t, width)
	require.Zero(t, height)
	require.True(t, fail, "a real decode failure gets the legacy sentinel")
}
