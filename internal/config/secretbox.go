package config

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/secretbox"
)

type SecretBox struct {
	ActiveVersion byte
	Keys          map[byte]secretbox.Key
}

func LoadSecretBox() (SecretBox, error) {
	return LoadSecretBoxKeys([]byte(os.Getenv("SECRETBOX_KEYS")))
}

// LoadSecretBoxKeys loads the SECRETBOX_KEYS JSON from a private file operand
// using the same active version and validation as LoadSecretBox.
func LoadSecretBoxKeys(keyring []byte) (SecretBox, error) {
	active, err := strconv.ParseUint(os.Getenv("SECRETBOX_ACTIVE_VERSION"), 10, 8)
	if err != nil {
		return SecretBox{}, logging.Diagnostic("SECRETBOX_ACTIVE_VERSION must be a byte-sized unsigned integer")
	}
	var encoded map[string]string
	if err := json.Unmarshal(keyring, &encoded); err != nil || len(encoded) == 0 {
		return SecretBox{}, logging.Diagnostic("SECRETBOX_KEYS must contain version-keyed base64 AES-256 keys")
	}
	keys := make(map[byte]secretbox.Key, len(encoded))
	for name, value := range encoded {
		version, err := strconv.ParseUint(name, 10, 8)
		if err != nil || strconv.FormatUint(version, 10) != name {
			return SecretBox{}, logging.Diagnostic("SECRETBOX_KEYS versions must be canonical byte-sized unsigned integers")
		}
		raw, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return SecretBox{}, logging.Diagnostic("SECRETBOX_KEYS requires base64-encoded keys")
		}
		key, err := secretbox.NewKey(byte(version), raw)
		clear(raw)
		if err != nil {
			return SecretBox{}, logging.Diagnostic(fmt.Sprintf("SECRETBOX_KEYS version %d", version)).Wrap(err)
		}
		keys[byte(version)] = key
	}
	if _, ok := keys[byte(active)]; !ok {
		return SecretBox{}, logging.Diagnostic("SECRETBOX_KEYS does not contain the active version")
	}
	return SecretBox{ActiveVersion: byte(active), Keys: keys}, nil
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
