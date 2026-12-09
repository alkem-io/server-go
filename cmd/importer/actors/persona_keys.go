package actors

import (
	"fmt"
	"io"
	"os"

	"github.com/alkem-io/server-go/cmd/importer/virtualcontributors"
	"github.com/alkem-io/server-go/internal/config"
)

func readPersonaKeys(legacyFile, targetFile string) (keys virtualcontributors.Keys, err error) {
	keys.Legacy, err = readPersonaKeyFile(legacyFile, "legacy-encryption-key-file")
	if err != nil {
		return keys, err
	}
	defer func() {
		if err != nil {
			clear(keys.Legacy)
		}
	}()
	if legacyFile != "" && len(keys.Legacy) != 32 {
		return keys, fmt.Errorf("import: --legacy-encryption-key-file must contain exactly 32 raw bytes")
	}
	if targetFile == "" {
		return keys, nil
	}
	keyring, err := readPersonaKeyFile(targetFile, "target-secretbox-key-file")
	if err != nil {
		return keys, err
	}
	defer clear(keyring)
	settings, err := config.LoadSecretBoxKeys(keyring)
	if err != nil {
		return keys, fmt.Errorf("import: --target-secretbox-key-file: %w", err)
	}
	active := settings.Keys[settings.ActiveVersion]
	keys.Target = &active
	return keys, nil
}

func readPersonaKeyFile(path, flag string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	file, err := os.Open(path) //nolint:gosec // private offline operator operand
	if err != nil {
		return nil, fmt.Errorf("import: --%s: %w", flag, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("import: --%s: %w", flag, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("import: --%s requires a regular file with mode 0600", flag)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		clear(data)
		return nil, fmt.Errorf("import: --%s: %w", flag, err)
	}
	return data, nil
}
