package posts

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeBoardReturnsTheExactSnapshot(t *testing.T) {
	snapshot := []byte{0x01, 0x02, 0xff, 0x00, 0x7f}
	var compressed bytes.Buffer
	w := zlib.NewWriter(&compressed)
	_, err := w.Write([]byte(base64.StdEncoding.EncodeToString(snapshot) + "\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	decoded, err := decodeBoard(base64.StdEncoding.EncodeToString(compressed.Bytes()))
	require.NoError(t, err)
	require.Equal(t, snapshot, decoded)
	_, err = decodeBoard("not base64!")
	require.Error(t, err, "an undecodable board stops the import")
}
