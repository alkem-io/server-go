package config

import (
	"encoding/json"
	"os"

	"github.com/alkem-io/server-go/internal/logging"
)

type FileStorageCredential struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	Region    string `json:"region"`
	// SSE is required for every S3 write target: true requests SSE-S3 on every put, false sends none.
	// A legacy source read by the storage migration does not need it.
	SSE *bool `json:"sse"`
}

func LoadFileStorageCredentials() (map[string]FileStorageCredential, error) {
	raw := os.Getenv("FILE_STORAGE_CREDENTIALS")
	if raw == "" {
		return map[string]FileStorageCredential{}, nil
	}
	var result map[string]FileStorageCredential
	if err := json.Unmarshal([]byte(raw), &result); err != nil || result == nil {
		return nil, logging.Diagnostic("FILE_STORAGE_CREDENTIALS must be a target-keyed object")
	}
	return result, nil
}
