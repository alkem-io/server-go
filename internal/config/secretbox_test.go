package config_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/secretbox"
)

func TestSecretBoxConfigurationUsesLegacyKeyFormat(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x12}, 32))
	t.Setenv("ENCRYPTION_KEY", encoded)
	settings, err := config.LoadSecretBox()
	require.NoError(t, err)
	require.Equal(t, byte(1), settings.ActiveVersion)
	require.Len(t, settings.Keys, 1)
	id := uuid.New()
	envelope := secretbox.Seal(settings.Keys[settings.ActiveVersion], id, []byte("fixture"))
	require.Equal(t, byte(1), envelope[0])
	opened, err := secretbox.Open(settings.Keys, id, envelope)
	require.NoError(t, err)
	require.Equal(t, []byte("fixture"), opened)
}

func TestSecretBoxConfigurationRefusesMalformedKeysWithoutLeakingThem(t *testing.T) {
	invalidLength := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x34}, 16))
	for _, encoded := range []string{"", invalidLength, "invalid-base64-secret"} {
		t.Setenv("ENCRYPTION_KEY", encoded)
		_, err := config.LoadSecretBox()
		require.Error(t, err)
		require.NotContains(t, err.Error(), invalidLength)
		require.NotContains(t, err.Error(), "invalid-base64-secret")
	}
}
