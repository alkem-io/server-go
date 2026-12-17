package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountCreationDocumentKeepsReasonsAndUnlimited(t *testing.T) {
	t.Parallel()
	var options accountCreation
	empty, err := options.document()
	require.NoError(t, err)
	require.JSONEq(t, "[]", string(empty))

	exhausted := int32(0)
	options.add("innovation_pack", "account-innovation-pack", true, false, &exhausted)
	options.add("space", "account-space-free", false, true, nil)
	options.add("space", "account-space-plus", true, true, nil)
	document, err := options.document()
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"kind":"innovation_pack","allowed":false,"reason":"ENTITLEMENT","byEntitlement":[
			{"name":"account-innovation-pack","allowed":false,"reason":"ENTITLEMENT","remaining":0}]},
		{"kind":"space","allowed":true,"reason":"PRIVILEGE","byEntitlement":[
			{"name":"account-space-free","allowed":false,"reason":"PRIVILEGE","remaining":null},
			{"name":"account-space-plus","allowed":true,"reason":null,"remaining":null}]}
	]`, string(document))
}
