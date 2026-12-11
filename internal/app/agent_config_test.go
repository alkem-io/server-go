package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

func TestAgentConfigurationRejectsUndeclaredPrivilege(t *testing.T) {
	persona := AgentPersona{
		Policy: json.RawMessage(`{"privilege":"update-content"}`),
		Config: json.RawMessage(`{}`),
	}
	_, _, err := persona.configuration()
	require.ErrorIs(t, err, domain.ErrUnavailable)

	persona.Policy = json.RawMessage(`{"privilege":"UPDATE_CONTENT","paths":["/model"],"value_schema":{"type":"object"}}`)
	policy, _, err := persona.configuration()
	require.NoError(t, err)
	require.Equal(t, credential.PrivilegeUpdateContent(), policy.Privilege)
	require.Equal(t, []string{"/model"}, policy.Paths)
	require.JSONEq(t, `{"type":"object"}`, string(policy.Schema))
}
