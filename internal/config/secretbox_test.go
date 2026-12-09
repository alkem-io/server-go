package config_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/secretbox"
)

func TestSecretBoxConfigurationRotationAndRequiredValues(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x12}, 32))
	keys, err := json.Marshal(map[string]string{"0": encoded, "255": encoded})
	require.NoError(t, err)
	t.Setenv("SECRETBOX_ACTIVE_VERSION", "255")
	t.Setenv("SECRETBOX_KEYS", string(keys))
	settings, err := config.LoadSecretBox()
	require.NoError(t, err)
	require.Equal(t, byte(255), settings.ActiveVersion)
	require.Len(t, settings.Keys, 2)
	id := uuid.New()
	envelope := secretbox.Seal(settings.Keys[settings.ActiveVersion], id, []byte("fixture"))
	require.Equal(t, byte(255), envelope[0])
	opened, err := secretbox.Open(settings.Keys, id, envelope)
	require.NoError(t, err)
	require.Equal(t, []byte("fixture"), opened)

	for _, active := range []string{"", "-1", "256", "missing", "1"} {
		t.Setenv("SECRETBOX_ACTIVE_VERSION", active)
		_, err := config.LoadSecretBox()
		require.Error(t, err)
	}
}

func TestSecretBoxConfigurationRefusesMalformedKeysWithoutLeakingThem(t *testing.T) {
	invalidLength := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x34}, 16))
	valid := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x56}, 32))
	for _, encoded := range []string{
		"", "null", "{}", "[]", "not-json", `{"0":7}`,
		`{"missing":"` + valid + `"}`, `{"256":"` + valid + `"}`, `{"00":"` + valid + `"}`,
		`{"0":"invalid-base64-secret"}`, `{"0":"` + invalidLength + `"}`,
	} {
		t.Setenv("SECRETBOX_ACTIVE_VERSION", "0")
		t.Setenv("SECRETBOX_KEYS", encoded)
		_, err := config.LoadSecretBox()
		require.Error(t, err)
		require.NotContains(t, err.Error(), valid)
		require.NotContains(t, err.Error(), invalidLength)
		require.NotContains(t, err.Error(), "invalid-base64-secret")
	}
}
