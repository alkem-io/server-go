package config

import (
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/logging"
)

func LoadCore() (*Config, error) {
	inputs, err := OpenInputs("core")
	if err != nil {
		return nil, logging.Diagnostic("read deployment configuration").Annotate(err)
	}
	cfg, err := loadConfig(inputs)
	if err != nil {
		return nil, logging.Diagnostic("validate Core settings").Annotate(err)
	}
	if err := ValidatePublicOrigin(cfg.Identity.PublicBaseURL); err != nil {
		return nil, err
	}
	if err := validateIdentity(cfg); err != nil {
		return nil, err
	}
	if matrixConfigurationPresent(inputs) {
		if cfg.Matrix, err = loadCoreMatrix(inputs, cfg.DB.PoolMax); err != nil {
			return nil, err
		}
	}
	cfg.Notifications, err = loadNotificationProviders(inputs)
	if err != nil {
		return nil, logging.Diagnostic("validate notification settings").Annotate(err)
	}
	if err := loadCorePolicy(inputs, cfg); err != nil {
		return nil, logging.Diagnostic("validate Core policy settings").Annotate(err)
	}
	if err := loadBootstrap(&cfg.Bootstrap, cfg.Server.Production, inputs); err != nil {
		return nil, logging.Diagnostic("read bootstrap configuration").Annotate(err)
	}
	cfg.CapabilityConsumerBackoff, err = consumerBackoff(inputs.Get("CAPABILITY_CONSUMER_BACKOFF"))
	if err != nil {
		return nil, err
	}
	if cfg.Reporting, err = loadReporting(inputs); err != nil {
		return nil, err
	}
	if cfg.Geocoding, err = loadGeocoding(inputs); err != nil {
		return nil, err
	}
	if cfg.Search, err = loadSearch(inputs); err != nil {
		return nil, err
	}
	return cfg, inputs.Err()
}

// loadCoreMatrix reads and validates the Matrix settings, the sync runtime and its database slots.
func loadCoreMatrix(inputs *Inputs, poolMax int) (Matrix, error) {
	m, err := loadMatrix(inputs)
	if err != nil {
		return Matrix{}, logging.Diagnostic("validate Matrix settings").Annotate(err)
	}
	if err := m.Sync.Validate(devtoken.DecodeKey(m.Sync.TokenKey)); err != nil {
		return Matrix{}, logging.Diagnostic("validate Matrix sync settings").Annotate(err)
	}
	if m.Sync.DBSlots, err = syncDBSlots(inputs, poolMax); err != nil {
		return Matrix{}, logging.Diagnostic("validate Matrix sync settings").Annotate(err)
	}
	return m, nil
}

func consumerBackoff(value string) ([]time.Duration, error) {
	var delays []time.Duration
	for raw := range strings.SplitSeq(value, ",") {
		delay, err := time.ParseDuration(strings.TrimSpace(raw))
		if err != nil || delay <= 0 {
			return nil, logging.Diagnostic("CAPABILITY_CONSUMER_BACKOFF is required: a comma-separated list of positive durations")
		}
		delays = append(delays, delay)
	}
	return delays, nil
}

func matrixConfigurationPresent(inputs *Inputs) bool {
	for _, key := range []string{
		"MATRIX_SERVER_NAME", "MATRIX_HOMESERVER_URL", "MATRIX_MAX_REQUEST_BYTES",
		"MATRIX_SYNC_TOKEN_KEY", "MATRIX_SYNC_MAX_WAIT", "MATRIX_SYNC_POLL", "MATRIX_SYNC_TYPING_HORIZON",
		"MATRIX_LIVEKIT_SERVICE_URL", "MATRIX_TURN_SHARED_SECRET",
	} {
		if inputs.Get(key) != "" {
			return true
		}
	}
	return len(inputs.List("MATRIX_TURN_URIS", nil)) != 0
}
