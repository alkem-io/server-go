package app

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// A push whose registration used up its calls is recorded as given up even when a sibling's ring ended meanwhile.
func TestPushGiveUpOutranksAnEndedRing(t *testing.T) {
	state, outcome := deliveryResult(1, 5, errors.Join(ErrNotificationGivenUp, ErrNotificationRingEnded))
	require.Equal(t, []string{"dead_letter", "exhausted"}, []string{state, *outcome})
}
