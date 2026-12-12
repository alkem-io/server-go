package kratos

import (
	"testing"
	"time"
)

// ShortenAdminDeadline replaces the admin deadline for one test and returns the production value.
func ShortenAdminDeadline(t *testing.T, d time.Duration) time.Duration {
	t.Helper()
	production := adminDeadline
	adminDeadline = d
	t.Cleanup(func() { adminDeadline = production })
	return production
}
