package credential

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A label held as data becomes a Privilege only when the schema declares it; anything else is refused at the decode.
func TestParsePrivilegeAcceptsOnlyDeclaredLabels(t *testing.T) {
	require.NotEmpty(t, privileges)
	for label, want := range privileges {
		got, err := ParsePrivilege(label)
		require.NoError(t, err, label)
		require.Equal(t, want, got)
		require.Equal(t, label, got.String())
	}
	got, err := ParsePrivilege("UPDATE_CONTENT")
	require.NoError(t, err)
	require.Equal(t, PrivilegeUpdateContent(), got)
	for _, label := range []string{"", "read", "internal", "update-content", " READ", "READ "} {
		_, err := ParsePrivilege(label)
		require.Error(t, err, "%q", label)
	}
}
