package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

// documentOpenSettings are the settings of the file container and the collab signer. A fixture runs without them unless
// its test sets one.
var documentOpenSettings = []string{"FILE_INTERNAL_URL", "COLLAB_PUBLIC_BASE_URL", "COLLAB_SESSION_TTL", "COLLAB_SESSION_KEY_ID", "COLLAB_SESSION_SIGNING_KEY"}

// TestMain gives the test process the environment the fixtures share, before any test runs: Core reads its settings
// from the environment, and a test that sets the environment itself cannot run in parallel. The values are the ones
// the fixture helpers set for each test before; a test that needs another value still sets it with t.Setenv, which
// puts this one back when the test ends, and stays serial.
func TestMain(m *testing.M) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	settings := map[string]string{"UPLOAD_KEY_ID": "core-upload-test", "UPLOAD_PRIVATE_KEY": base64.StdEncoding.EncodeToString(private)}
	for name, value := range documentTestSettings {
		settings[name] = value
	}
	for name, value := range settings {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
	for _, name := range documentOpenSettings {
		if err := os.Unsetenv(name); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

// documentTestSettings are the settings documentTestConfig loads Core's configuration with.
var documentTestSettings = map[string]string{
	"IDENTITY_ENABLED": "true", "KRATOS_OIDC_ENABLED_PROVIDERS": "", "DB_TRANSACTION_TIMEOUT": "30s", "CAPABILITY_CONSUMER_BACKOFF": "1s",
	"OIDC_HTTP_TIMEOUT": "5s", "OIDC_SESSION_COOKIE_IDLE_TTL_S": "60", "OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S": "120",
	"SESSION_SIGNING_KEY": strings.Repeat("ab", 32), "PRE_AUTH_COOKIE_SIGNING_KEY": strings.Repeat("cd", 32),
}
