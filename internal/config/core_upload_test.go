package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUploadSigningKeyRefusesMissingMalformedAndInconsistentPrivateKeys(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	inconsistent := append([]byte{}, private...)
	inconsistent[len(inconsistent)-1] ^= 1
	for _, tc := range []struct{ kid, key string }{
		{"", ""}, {"upload", "bad"}, {"", base64.StdEncoding.EncodeToString(private)},
		{"upload", base64.StdEncoding.EncodeToString(private[:32])},
		{"upload", base64.StdEncoding.EncodeToString(inconsistent)},
	} {
		_, _, err := UploadSigning{Name: tc.kid, Private: tc.key}.Key()
		require.Error(t, err)
	}
	kid, key, err := UploadSigning{Name: "upload", Private: base64.StdEncoding.EncodeToString(private)}.Key()
	require.NoError(t, err)
	require.Equal(t, "upload", kid)
	require.Equal(t, private, key)
}
