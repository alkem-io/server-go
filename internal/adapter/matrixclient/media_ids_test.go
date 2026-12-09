package matrixclient

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMediaLocatorCodec(t *testing.T) {
	ids := MatrixIDs{Server: "alkemio.test:8448"}
	locator := uuid.MustParse("00112233-4455-6677-8899-aabbccddeeff")
	uri := ids.Media(locator)
	require.Equal(t, "mxc://alkemio.test:8448/"+locator.String(), uri)
	decoded, err := ids.ParseMedia(uri)
	require.NoError(t, err)
	require.Equal(t, locator, decoded)
	for _, invalid := range []string{
		"https://alkemio.test:8448/" + locator.String(),
		"mxc://foreign.test/" + locator.String(),
		"mxc://alkemio.test:8448",
		"mxc://alkemio.test:8448/",
		"mxc://alkemio.test:8448/" + strings.ToUpper(locator.String()),
		"mxc://alkemio.test:8448/" + strings.ReplaceAll(locator.String(), "-", ""),
		uri + "/original", uri + "?download=true", uri + "#avatar",
		"mxc://alkemio.test:8448/%30" + locator.String()[1:],
	} {
		_, err := ids.ParseMedia(invalid)
		require.ErrorIs(t, err, ErrForeignID, invalid)
	}
}
