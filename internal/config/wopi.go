package config

import (
	"strconv"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

// WOPI configures the WOPI/Collabora service moved into the file container, under the imported service's own variable
// names and defaults. It is mounted only when WOPI_COLLABORA_URL is set.
type WOPI struct {
	CollaboraURL         string
	BaseURL              string
	CallbackURL          string
	FrontendOrigin       string
	TokenSecret          string
	ProofValidation      bool
	MaxLockLifetime      time.Duration
	ContributionWindow   time.Duration
	PreviewQueueCapacity int
}

func loadWOPI(inputs *Inputs) (WOPI, error) {
	w := WOPI{CollaboraURL: inputs.String("WOPI_COLLABORA_URL", ""), BaseURL: inputs.String("WOPI_BASE_URL", ""), CallbackURL: inputs.String("WOPI_CALLBACK_URL", ""),
		FrontendOrigin: inputs.String("WOPI_FRONTEND_ORIGIN", ""), TokenSecret: inputs.String("WOPI_TOKEN_SECRET", "")}
	if w.CollaboraURL == "" {
		return w, nil
	}
	if w.BaseURL == "" || w.TokenSecret == "" {
		return WOPI{}, logging.Diagnostic("WOPI_BASE_URL and WOPI_TOKEN_SECRET are required when WOPI_COLLABORA_URL is set")
	}
	proof, err := strconv.ParseBool(inputs.String("WOPI_PROOF_VALIDATION", "true"))
	if err != nil {
		return WOPI{}, logging.Diagnostic("WOPI_PROOF_VALIDATION must be true or false").Wrap(err)
	}
	w.ProofValidation = proof
	if w.MaxLockLifetime, err = time.ParseDuration(inputs.String("WOPI_MAX_LOCK_LIFETIME", "4h")); err != nil || w.MaxLockLifetime < 0 {
		return WOPI{}, logging.Diagnostic("WOPI_MAX_LOCK_LIFETIME must be a non-negative duration")
	}
	if w.ContributionWindow, err = time.ParseDuration(inputs.String("CONTRIBUTION_WINDOW", "600s")); err != nil || w.ContributionWindow <= 0 {
		return WOPI{}, logging.Diagnostic("CONTRIBUTION_WINDOW must be a positive duration")
	}
	if w.PreviewQueueCapacity, err = strconv.Atoi(inputs.String("WOPI_PREVIEW_RENDER_QUEUE_CAPACITY", "8")); err != nil || w.PreviewQueueCapacity < 0 {
		return WOPI{}, logging.Diagnostic("WOPI_PREVIEW_RENDER_QUEUE_CAPACITY must be a non-negative integer")
	}
	return w, nil
}
