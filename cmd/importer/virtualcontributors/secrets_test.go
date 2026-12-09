package virtualcontributors

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/secretbox"
)

func TestPersonaLegacySecrets(t *testing.T) {
	legacyKey := make([]byte, 32)
	target, err := secretbox.NewKey(2, make([]byte, 32))
	require.NoError(t, err)
	block, err := aes.NewCipher(legacyKey)
	require.NoError(t, err)
	iv := make([]byte, aes.BlockSize)
	_, err = rand.Read(iv)
	require.NoError(t, err)
	padded := append([]byte("fixture-secret"), 2, 2)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(padded, padded)
	mac := hmac.New(sha256.New, legacyKey)
	mac.Write(padded)
	mac.Write(iv)
	envelope, err := json.Marshal(map[string][]byte{"iv": iv, "cipherText": padded, "hmac": mac.Sum(nil)})
	require.NoError(t, err)
	encoded := base64.StdEncoding.EncodeToString(envelope)
	plain, err := openLegacy(legacyKey, encoded)
	require.NoError(t, err)
	require.Equal(t, "fixture-secret", string(plain))

	wrongKey := append([]byte(nil), legacyKey...)
	wrongKey[0] = 1
	_, err = openLegacy(wrongKey, encoded)
	require.ErrorIs(t, err, errLegacySecret)

	encodedInput, err := json.Marshal(map[string]any{"external": map[string]string{"apiKey": encoded}})
	require.NoError(t, err)
	var p persona
	require.NoError(t, json.Unmarshal(encodedInput, &p))
	require.NoError(t, p.prepare(Keys{Legacy: legacyKey, Target: &target}))
	require.Empty(t, p.Refusal)
	require.NotNil(t, p.SecretID)
	require.EqualValues(t, 7, p.SecretID.Version())
	ciphertext, err := hex.DecodeString(p.Ciphertext)
	require.NoError(t, err)
	resealed, err := secretbox.Open(map[byte]secretbox.Key{2: target}, *p.SecretID, ciphertext)
	require.NoError(t, err)
	require.Equal(t, plain, resealed)
	require.Nil(t, p.External)
}
