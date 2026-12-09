package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"

	"github.com/alkem-io/server-go/internal/logging"
)

func UploadSigningKey() (string, ed25519.PrivateKey, error) {
	return fileSigningKey("UPLOAD_KEY_ID", "UPLOAD_PRIVATE_KEY", os.Getenv("UPLOAD_KEY_ID"))
}

func fileSigningKey(idName, privateName, keyName string) (string, ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(os.Getenv(privateName))
	if err != nil || keyName == "" || len(raw) != ed25519.PrivateKeySize || !bytes.Equal(raw, ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize])) {
		return "", nil, logging.Diagnostic(idName + " and " + privateName + " must contain a dedicated named base64 Ed25519 private key")
	}
	return keyName, ed25519.PrivateKey(raw), nil
}
