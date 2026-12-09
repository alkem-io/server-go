//go:build !vips

package alkemio

import (
	"log/slog"

	internalconfig "github.com/alkem-io/server-go/internal/config"
)

// Mount without the vips tag has no signer whatever the settings: it never parses them and, when any
// is present, says so once.
func Mount(trust internalconfig.Trust, _ *Store, logger *slog.Logger) (*Signer, error) {
	if trust.Present {
		logger.Warn("signer not compiled in")
	}
	return nil, nil
}
