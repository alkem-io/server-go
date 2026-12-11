package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseLabelsReadsTheEnumInOrder(t *testing.T) {
	schema := "CREATE TYPE public.authz_other AS ENUM ('x');\nCREATE TYPE public.authz_privilege AS ENUM (\n  'READ','UPDATE_CONTENT',\n  'ACTOR_API_KEY_MINT'\n);\n"
	labels, err := parseLabels(schema)
	require.NoError(t, err)
	require.Equal(t, []string{"READ", "UPDATE_CONTENT", "ACTOR_API_KEY_MINT"}, labels)
	out, err := render(labels)
	require.NoError(t, err)
	require.Contains(t, string(out), "func PrivilegeUpdateContent() Privilege {\n\treturn Privilege{name: \"UPDATE_CONTENT\"}\n}")
	require.Contains(t, string(out), "func PrivilegeActorAPIKeyMint() Privilege {\n\treturn Privilege{name: \"ACTOR_API_KEY_MINT\"}\n}")
	require.Regexp(t, `"READ":\s+PrivilegeRead\(\),`, string(out))
}

func TestParseLabelsRefusesAMalformedEnum(t *testing.T) {
	for name, schema := range map[string]string{
		"missing":    "CREATE TYPE public.authz_other AS ENUM ('READ');",
		"twice":      "CREATE TYPE public.authz_privilege AS ENUM ('READ');\nCREATE TYPE public.authz_privilege AS ENUM ('READ');",
		"duplicate":  "CREATE TYPE public.authz_privilege AS ENUM ('READ','READ');",
		"lower case": "CREATE TYPE public.authz_privilege AS ENUM ('READ','update');",
		"unquoted":   "CREATE TYPE public.authz_privilege AS ENUM (READ);",
	} {
		_, err := parseLabels(schema)
		require.Error(t, err, name)
	}
}
