package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWOPIPublicKeysDedicatedRotationAndFailures(t *testing.T) {
	key := make([]byte, ed25519.PublicKeySize)
	encoded := base64.StdEncoding.EncodeToString(key)
	t.Setenv("WOPI_PUBLIC_KEYS", `{"current":"`+encoded+`","retired":"`+encoded+`"}`)
	keys, err := WOPIPublicKeys()
	require.NoError(t, err)
	require.Len(t, keys, 2)
	require.Equal(t, ed25519.PublicKey(key), keys["retired"])
	for _, raw := range []string{"", "null", "{}", `{"":"` + encoded + `"}`, `{"key":"bad"}`, `{"key":"YQ=="}`, `[]`, `{"key":1}`} {
		t.Setenv("WOPI_PUBLIC_KEYS", raw)
		_, err = WOPIPublicKeys()
		require.ErrorContains(t, err, "WOPI_PUBLIC_KEYS")
	}
}
