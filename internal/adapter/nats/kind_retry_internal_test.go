package nats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A fact is retried ever more slowly, then every half minute for as long as it fails: the delay never ends the retrying.
func TestKindRetryDelayGrowsToHalfAMinuteAndStays(t *testing.T) {
	for delivered, want := range map[uint64]time.Duration{
		1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 4: 8 * time.Second, 5: 16 * time.Second,
		6: 30 * time.Second, 7: 30 * time.Second, 1000: 30 * time.Second, 1 << 62: 30 * time.Second,
	} {
		require.Equal(t, want, kindRetryDelay(delivered), "after delivery %d", delivered)
	}
}
