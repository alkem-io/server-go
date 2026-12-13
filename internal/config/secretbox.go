package config

import (
	"encoding/base64"
	"os"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/secretbox"
)

type SecretBox struct {
	ActiveVersion byte
	Keys          map[byte]secretbox.Key
}

func LoadSecretBox() (SecretBox, error) {
	raw, err := base64.StdEncoding.DecodeString(os.Getenv("ENCRYPTION_KEY"))
	defer clear(raw)
	if err != nil {
		return SecretBox{}, logging.Diagnostic("ENCRYPTION_KEY must be base64-encoded")
	}
	const version = 1
	key, err := secretbox.NewKey(version, raw)
	if err != nil {
		return SecretBox{}, logging.Diagnostic("ENCRYPTION_KEY must decode to 32 bytes")
	}
	return SecretBox{ActiveVersion: version, Keys: map[byte]secretbox.Key{version: key}}, nil
}

func SealPersonaSecret(id uuid.UUID, plaintext []byte) ([]byte, error) {
	keyring, err := LoadSecretBox()
	if err != nil {
		return nil, err
	}
	return secretbox.Seal(keyring.Keys[keyring.ActiveVersion], id, plaintext), nil
}

func OpenPersonaSecret(id uuid.UUID, ciphertext []byte) ([]byte, error) {
	keyring, err := LoadSecretBox()
	if err != nil {
		return nil, err
	}
	return secretbox.Open(keyring.Keys, id, ciphertext)
}
