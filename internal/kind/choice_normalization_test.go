package kind

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChoiceKeyUsesDeclaredUnicodeEquality(t *testing.T) {
	for _, test := range []struct{ input, key string }{
		{" \tBlue\u00a0\u2003SKY\n", "blue sky"},
		{"Straße", "strasse"},
		{"STRASSE", "strasse"},
		{"e\u0301", "é"},
		{"É", "é"},
		{" \u00a0\n", ""},
	} {
		require.Equal(t, test.key, ChoiceKey(test.input))
	}
}
