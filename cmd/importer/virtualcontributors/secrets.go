package virtualcontributors

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/alkem-io/server-go/internal/secretbox"
)

type Keys struct {
	Legacy []byte
	Target *secretbox.Key
}

var errLegacySecret = errors.New("invalid legacy secret envelope")

// @hedger/nestjs-encryption 0.1.5 encodes the AES-CBC envelope as base64 JSON
// and authenticates ciphertext || IV with HMAC-SHA256 before decryption.
func openLegacy(key []byte, encoded string) ([]byte, error) {
	var envelope struct {
		IV         []byte `json:"iv"`
		HMAC       []byte `json:"hmac"`
		Ciphertext []byte `json:"cipherText"`
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(data, &envelope) != nil || len(envelope.IV) != aes.BlockSize ||
		len(envelope.Ciphertext) == 0 || len(envelope.Ciphertext)%aes.BlockSize != 0 {
		return nil, errLegacySecret
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(envelope.Ciphertext)
	mac.Write(envelope.IV)
	if !hmac.Equal(mac.Sum(nil), envelope.HMAC) {
		return nil, errLegacySecret
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errLegacySecret
	}
	cipher.NewCBCDecrypter(block, envelope.IV).CryptBlocks(envelope.Ciphertext, envelope.Ciphertext)
	padding := int(envelope.Ciphertext[len(envelope.Ciphertext)-1])
	if padding < 1 || padding > aes.BlockSize ||
		!bytes.Equal(envelope.Ciphertext[len(envelope.Ciphertext)-padding:], bytes.Repeat([]byte{byte(padding)}, padding)) {
		return nil, errLegacySecret
	}
	plaintext := envelope.Ciphertext[:len(envelope.Ciphertext)-padding]
	if !utf8.Valid(plaintext) {
		return nil, errLegacySecret
	}
	return plaintext, nil
}
