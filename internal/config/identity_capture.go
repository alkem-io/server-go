package config

import (
	"os"
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

type IdentityCapture struct {
	DatabaseURL  string
	PollInterval time.Duration
}

func parseIdentityCapture(poll string) (IdentityCapture, error) {
	capture := IdentityCapture{DatabaseURL: strings.TrimSpace(os.Getenv("KRATOS_CAPTURE_DATABASE_URL"))}
	if capture.DatabaseURL == "" {
		return capture, logging.Diagnostic("KRATOS_CAPTURE_DATABASE_URL is required")
	}
	var err error
	capture.PollInterval, err = time.ParseDuration(poll)
	if err != nil || capture.PollInterval <= 0 {
		return capture, logging.Diagnostic("IDENTITY_CAPTURE_POLL_INTERVAL is required and must be a positive duration")
	}
	return capture, nil
}
