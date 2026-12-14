package actors

import (
	"fmt"
	"io"
	"os"

	"github.com/alkem-io/server-go/cmd/importer/virtualcontributors"
)

func readPersonaKey(path string) (virtualcontributors.LegacyKey, error) {
	const flag = "legacy-encryption-key-file"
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
	if len(data) != 32 {
		clear(data)
		return nil, fmt.Errorf("import: --%s must contain exactly 32 raw bytes", flag)
	}
	return data, nil
}
