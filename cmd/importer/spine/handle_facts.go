package spine

import (
	"errors"

	"github.com/google/uuid"
)

var ErrHandleFactsUnknown = errors.New("handle pre-pass: required source facts unknown")

// LegacyFamily is source provenance, never a runtime namespace or authorization kind.
type LegacyFamily string

func handleFacts(intent PreparedHandleIntent) error {
	if intent.EntityType == "" || intent.Scope == nil || *intent.Scope == uuid.Nil || intent.MintInput == nil ||
		intent.Kind == "" || intent.Source.Table == "" || intent.Source.Key == nil {
		return ErrHandleFactsUnknown
	}
	return nil
}
