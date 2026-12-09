package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

type Key struct {
	version byte
	cipher  cipher.AEAD
}

func NewKey(version byte, raw []byte) (Key, error) {
	block, err := aes.NewCipher(raw)
	if err != nil {
		return Key{}, fmt.Errorf("secret key: %w", err)
	}
	if len(raw) != 32 {
		return Key{}, errors.New("secret key must contain 32 bytes for AES-256")
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return Key{version: version, cipher: aead}, err
}

// Seal emits key version || 12-byte random nonce || GCM ciphertext and tag.
func Seal(key Key, secretID uuid.UUID, plaintext []byte) []byte {
	return key.cipher.Seal([]byte{key.version}, nil, plaintext, secretID[:]) // #nosec G407 -- NewGCMWithRandomNonce generates and prepends the nonce.
}

func Open(keys map[byte]Key, secretID uuid.UUID, envelope []byte) ([]byte, error) {
	if len(envelope) == 0 {
		return nil, errors.New("secret envelope has no key version")
	}
	key, ok := keys[envelope[0]]
	if !ok {
		return nil, fmt.Errorf("secret key version %d is unavailable", envelope[0])
	}
	return key.cipher.Open(nil, nil, envelope[1:], secretID[:])
}
