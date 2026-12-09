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
		t.Setenv("UPLOAD_KEY_ID", tc.kid)
		t.Setenv("UPLOAD_PRIVATE_KEY", tc.key)
		_, _, err := UploadSigningKey()
		require.Error(t, err)
	}
	t.Setenv("UPLOAD_KEY_ID", "upload")
	t.Setenv("UPLOAD_PRIVATE_KEY", base64.StdEncoding.EncodeToString(private))
	kid, key, err := UploadSigningKey()
	require.NoError(t, err)
	require.Equal(t, "upload", kid)
	require.Equal(t, private, key)
}
