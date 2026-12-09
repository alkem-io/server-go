package secretbox_test

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/secretbox"
)

func TestRowBoundEnvelopeAndKeyRotation(t *testing.T) {
	id := uuid.New()
	old, err := secretbox.NewKey(1, bytes.Repeat([]byte{0x12}, 32))
	require.NoError(t, err)
	current, err := secretbox.NewKey(2, bytes.Repeat([]byte{0x34}, 32))
	require.NoError(t, err)
	keys := map[byte]secretbox.Key{1: old, 2: current}
	plaintext := []byte("external engine fixture — κλειδί")

	first := secretbox.Seal(old, id, plaintext)
	second := secretbox.Seal(current, id, plaintext)
	require.Equal(t, byte(1), first[0])
	require.Equal(t, byte(2), second[0])
	require.Len(t, first, 1+12+len(plaintext)+16)
	require.NotEqual(t, second, secretbox.Seal(current, id, plaintext), "sealing must generate a fresh nonce")
	for _, envelope := range [][]byte{first, second} {
		opened, err := secretbox.Open(keys, id, envelope)
		require.NoError(t, err)
		require.Equal(t, plaintext, opened)
		_, err = secretbox.Open(keys, uuid.New(), envelope)
		require.Error(t, err, "ciphertext must remain bound to its secret row")
	}
	_, err = secretbox.Open(map[byte]secretbox.Key{2: current}, id, first)
	require.ErrorContains(t, err, "version 1 is unavailable")
	_, err = secretbox.Open(map[byte]secretbox.Key{2: old}, id, second)
	require.Error(t, err, "a different key must not decrypt the current envelope")
}

func TestWireFormatAndCorruptEnvelopeRefusal(t *testing.T) {
	raw := bytes.Repeat([]byte{0x56}, 32)
	key, err := secretbox.NewKey(255, raw)
	require.NoError(t, err)
	id := uuid.New()
	block, err := aes.NewCipher(raw)
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)
	nonce := bytes.Repeat([]byte{0x78}, 12)
	plaintext := []byte("independent wire fixture")
	envelope := append([]byte{255}, nonce...)
	envelope = append(envelope, aead.Seal(nil, nonce, plaintext, id[:])...)
	keys := map[byte]secretbox.Key{255: key}
	opened, err := secretbox.Open(keys, id, envelope)
	require.NoError(t, err)
	require.Equal(t, plaintext, opened)

	for _, offset := range []int{1, 12, 13, len(envelope) - 1} {
		tampered := bytes.Clone(envelope)
		tampered[offset] ^= 1
		_, err := secretbox.Open(keys, id, tampered)
		require.Error(t, err)
	}
	for _, size := range []int{0, 1, 12, 28, len(envelope) - 1} {
		_, err := secretbox.Open(keys, id, envelope[:size])
		require.Error(t, err)
	}
	_, err = secretbox.Open(nil, id, envelope)
	require.Error(t, err)
	empty := secretbox.Seal(key, id, nil)
	opened, err = secretbox.Open(keys, id, empty)
	require.NoError(t, err)
	require.Empty(t, opened)
}

func TestKeyAdmissionRequiresAES256(t *testing.T) {
	for _, size := range []int{0, 15, 16, 24, 31, 33} {
		_, err := secretbox.NewKey(0, make([]byte, size))
		require.Error(t, err)
	}
	_, err := secretbox.NewKey(0, make([]byte, 32))
	require.NoError(t, err)
}
