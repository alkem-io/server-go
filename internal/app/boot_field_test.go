package app

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// One rule for every kind: a declared field needs exactly its privilege; a kind that declares read_meta_fields serves
// its undeclared fields to READ (the allowlisted ones to READ_META); any other kind has no fallback, so a field it has
// not declared is denied whatever the caller holds.
func TestCanReadFieldHasNoReadFallbackOutsideKindsThatDeclareReadMetaFields(t *testing.T) {
	declared := map[string]string{"firstName": "READ", "settings": "UPDATE"}
	user := func(privileges ...string) *NodeHeader {
		return &NodeHeader{Type: "user", Privileges: privileges, Details: NodeDetails{ReadFieldPrivileges: declared}}
	}
	require.True(t, user("READ").CanReadField("firstName"))
	require.False(t, user("READ_META").CanReadField("firstName"))
	require.False(t, user("READ").CanReadField("settings"), "a declared field needs its own privilege, READ is not enough")
	require.True(t, user("READ", "UPDATE").CanReadField("settings"))
	require.False(t, user("READ", "UPDATE").CanReadField("lastName"), "an undeclared field of a kind without read_meta_fields is denied")
	bare := &NodeHeader{Type: "virtual_contributor", Privileges: []string{"READ", "UPDATE"}}
	require.False(t, bare.CanReadField("location"), "no declaration at all: nothing beyond the face for anyone")

	space := func(privileges ...string) *NodeHeader {
		return &NodeHeader{Type: "space", Privileges: privileges, Details: NodeDetails{ReadMetaFields: []string{"about"}}}
	}
	require.True(t, space("READ").CanReadField("anything"))
	require.True(t, space("READ_META").CanReadField("about"))
	require.False(t, space("READ_META").CanReadField("anything"))
	require.False(t, space().CanReadField("about"))
}
