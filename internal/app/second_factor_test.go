package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestSecondFactorDeadlineAndOriginalProof(t *testing.T) {
	settings := []SecondFactorSetting{
		{Value: json.RawMessage(`{"security":{"second_factor_required":true,"second_factor_required_since":"2026-01-03T00:00:00Z"}}`)},
		{Platform: true, Value: json.RawMessage(`{"security":{"second_factor_required_for_platform_roles":true,"second_factor_required_for_platform_roles_since":"2026-01-02T00:00:00Z"}}`)},
		{Value: json.RawMessage(`{"security":{"second_factor_required":false,"second_factor_required_since":"2025-01-01T00:00:00Z"}}`)},
	}
	deadline := time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name         string
		proof        SessionInfo
		refused      bool
		secondNeeded bool
	}{
		{"password only", SessionInfo{}, true, false},
		{"AAL2 counted zero", SessionInfo{AAL2: true, SecondFactorWays: new(0)}, true, true},
		{"AAL2 counted one", SessionInfo{AAL2: true, SecondFactorWays: new(1)}, true, true},
		{"AAL2 counted two", SessionInfo{AAL2: true, SecondFactorWays: new(2)}, false, false},
		{"verified bearer or older session", SessionInfo{AAL2: true}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rule, err := evaluateSecondFactor(settings, c.proof)
			require.NoError(t, err)
			require.Equal(t, &deadline, rule.Deadline)
			require.Equal(t, c.proof.AAL2, rule.Satisfied)
			require.Equal(t, c.secondNeeded, rule.SecondWayNeeded)
			require.False(t, rule.RefusedAt(deadline.Add(-time.Nanosecond)))
			require.Equal(t, c.refused, rule.RefusedAt(deadline))
		})
	}
	for _, malformed := range []SecondFactorSetting{
		{Value: json.RawMessage(`{"security":17}`)},
		{Value: json.RawMessage(`{"security":{"second_factor_required":"true"}}`)},
		{Platform: true, Value: json.RawMessage(`{"security":{"second_factor_required_for_platform_roles":17}}`)},
		{Value: json.RawMessage(`{"security":{"second_factor_required":true,"second_factor_required_since":"not-a-date"}}`)},
	} {
		_, err := evaluateSecondFactor([]SecondFactorSetting{malformed}, SessionInfo{})
		require.ErrorIs(t, err, domain.ErrUnavailable)
	}
	uncovered, err := evaluateSecondFactor([]SecondFactorSetting{
		{Value: json.RawMessage(`{}`)}, {Value: json.RawMessage(`{"security":null}`)},
		{Value: json.RawMessage(`{"security":{"second_factor_required":null}}`)},
		{Platform: true, Value: json.RawMessage(`{"security":{"second_factor_required_for_platform_roles":null}}`)},
	}, SessionInfo{})
	require.NoError(t, err)
	require.Nil(t, uncovered.Deadline)
	epoch, err := evaluateSecondFactor([]SecondFactorSetting{
		{Value: json.RawMessage(`{"security":{"second_factor_required":true,"second_factor_required_since":null}}`)},
	}, SessionInfo{})
	require.NoError(t, err)
	require.Equal(t, new(time.Unix(14*24*60*60, 0).UTC()), epoch.Deadline)
}
