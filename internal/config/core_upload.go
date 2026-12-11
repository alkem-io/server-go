package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"

	"github.com/alkem-io/server-go/internal/logging"
)

// UploadSigning is core's dedicated upload token key as the environment gives it; Key validates it where the signer is built.
type UploadSigning struct{ Name, Private string }

func (u UploadSigning) Key() (string, ed25519.PrivateKey, error) {
	return fileSigningKey("UPLOAD_KEY_ID", "UPLOAD_PRIVATE_KEY", u.Name, u.Private)
}

func fileSigningKey(idName, privateName, keyName, private string) (string, ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(private)
	if err != nil || keyName == "" || len(raw) != ed25519.PrivateKeySize || !bytes.Equal(raw, ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize])) {
		return "", nil, logging.Diagnostic(idName + " and " + privateName + " must contain a dedicated named base64 Ed25519 private key")
	}
	return keyName, ed25519.PrivateKey(raw), nil
}
