package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreparePhaseSidebarsLeavesSettingsAloneWithoutPhases(t *testing.T) {
	body := SpaceBody{Settings: json.RawMessage(`{"a":1}`)}
	require.NoError(t, body.preparePhaseSidebars(true))
	require.JSONEq(t, `{"a":1}`, string(body.Settings))
}
