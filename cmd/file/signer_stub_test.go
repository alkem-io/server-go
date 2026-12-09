//go:build !vips

package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAnUntaggedFileContainerWithTrustSettingsHasNoSigner is the no-signer witness's untagged case: the
// dev trust settings present, one of them a malformed YAML value it never reads, still no trust route, and the container says once
// that the signer is not compiled in.
func TestAnUntaggedFileContainerWithTrustSettingsHasNoSigner(t *testing.T) {
	malformedTrustYAML(t)
	logs := witnessNoSigner(t, map[string]string{"TRUST_GATEWAY_MODE": "fixtures", "TRUST_GATEWAY_ENV": "acceptance",
		"TRUST_GATEWAY_BASE_URL": "http://cleverbase-refmock:9000", "TRUST_GATEWAY_AUTH_DISABLED": "true"})
	require.Equal(t, 1, strings.Count(logs.String(), "signer not compiled in"))
}
