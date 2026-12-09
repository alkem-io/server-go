package app_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

type fileEndReader struct {
	data []byte
	end  error
}

func (r *fileEndReader) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.end
	}
	return n, nil
}

func TestVerifiedFileStreamRejectsCorruptionTruncationAndOversize(t *testing.T) {
	data := []byte("replicated exact bytes")
	expected := sha256.Sum256(data)
	for _, tc := range []struct {
		name  string
		data  []byte
		end   error
		valid bool
	}{
		{"complete", data, io.EOF, true},
		{"corrupt", []byte("replicated wrong bytes"), io.EOF, false},
		{"short clean EOF", data[:4], io.EOF, false},
		{"truncated transport", data[:4], io.ErrUnexpectedEOF, false},
		{"oversize", append(bytes.Clone(data), 'x'), io.EOF, false},
		{"transport error at expected length", data, io.ErrUnexpectedEOF, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := app.NewVerifiedFileReader(&fileEndReader{data: tc.data, end: tc.end}, expected, int64(len(data)))
			actual, err := io.ReadAll(source)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, data, actual)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestFileContentIdentityUsesSHA256(t *testing.T) {
	digest := app.NewFileHash()
	_, err := digest.Write([]byte("abc"))
	require.NoError(t, err)
	require.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", hex.EncodeToString(digest.Sum(nil)))
}
