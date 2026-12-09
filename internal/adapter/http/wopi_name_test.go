package http

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// RFC 2152 shifted sequences may end at a non-base64 character or end of input.
func TestWOPIRenameDecodesUTF7WithoutNormalizingNames(t *testing.T) {
	for _, fixture := range []struct{ encoded, plain string }{
		{"", ""}, {"Q3.Final", "Q3.Final"}, {"  Report  ", "  Report  "},
		{"a+-b", "a+b"}, {"A+ImIDkQ.", "A≢Α."}, {"Hi Mom -+Jjo--!", "Hi Mom -☺-!"},
		{"+ZeVnLIqe-", "日本語"}, {"+ZeVnLIqe", "日本語"}, {"+2D3eAA-", "😀"},
		{"folder/file", "folder/file"}, {"+AFw-file", "\\file"},
		{"R+AOk-sum+AOk +Z3FOrA-", "Résumé 東京"}, {"C+-+- Report", "C++ Report"},
	} {
		actual, err := decodeWOPIName(fixture.encoded)
		require.NoError(t, err, fixture.encoded)
		require.Equal(t, fixture.plain, actual)
	}
	for _, malformed := range []string{"+", "+?", "+A-", "+AEF-", "+2AA-", "+3AA-", "+2AAAAA-", "café", "~", "back\\slash", "\x7f"} {
		_, err := decodeWOPIName(malformed)
		require.ErrorIs(t, err, errWOPIName, malformed)
	}
}
