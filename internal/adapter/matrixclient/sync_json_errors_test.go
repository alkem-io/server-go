package matrixclient

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type rejectedTokenValue struct{ err error }

func (v rejectedTokenValue) MarshalJSON() ([]byte, error) { return nil, v.err }

func TestSealRejectsUnencodableValuesWithoutIssuingAToken(t *testing.T) {
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	cause := errors.New("token value cannot be encoded")
	token, err := tokens.seal(tokenFilter, rejectedTokenValue{err: cause})
	require.ErrorIs(t, err, cause)
	require.Empty(t, token)
	for _, value := range []any{func() {}, json.RawMessage(`{"unfinished":`)} {
		token, err := tokens.seal(tokenFilter, value)
		require.Error(t, err)
		require.Empty(t, token, "an encoding failure cannot become a signed empty/default envelope")
	}
}
