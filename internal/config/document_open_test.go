package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDocumentOpenConfigurationIsOptionalAndCompleteWhenSet(t *testing.T) {
	spacesCoreEnvironment(t)
	for _, name := range []string{"FILE_INTERNAL_URL", "COLLAB_PUBLIC_BASE_URL", "COLLAB_SESSION_TTL", "COLLAB_SESSION_KEY_ID", "COLLAB_SESSION_SIGNING_KEY"} {
		t.Setenv(name, "")
	}
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, DocumentOpen{}, cfg.DocumentOpen, "nothing configured opens nothing")

	t.Setenv("FILE_INTERNAL_URL", "http://file:8443/")
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Equal(t, "http://file:8443", cfg.DocumentOpen.FileInternalURL)
	for _, invalid := range []string{"https://file:8443", "/relative", "http://user:secret@file", "http://file/path", "http://file?x=1", "http://file#f", "http://["} {
		t.Setenv("FILE_INTERNAL_URL", invalid)
		_, err := LoadCore()
		require.ErrorContains(t, err, "FILE_INTERNAL_URL", invalid)
	}
	t.Setenv("FILE_INTERNAL_URL", "")

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	values := map[string]string{"COLLAB_PUBLIC_BASE_URL": "https://collab.example/documents", "COLLAB_SESSION_TTL": "1h",
		"COLLAB_SESSION_KEY_ID": "collab", "COLLAB_SESSION_SIGNING_KEY": base64.StdEncoding.EncodeToString(key)}
	for name, value := range values {
		t.Setenv(name, value)
	}
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Equal(t, &CollabSessions{PublicBase: "https://collab.example/documents", TTL: time.Hour, KeyID: "collab", PrivateKey: key}, cfg.DocumentOpen.Collab)
	for _, name := range []string{"COLLAB_SESSION_TTL", "COLLAB_SESSION_KEY_ID", "COLLAB_SESSION_SIGNING_KEY"} {
		t.Setenv(name, "")
		_, err := LoadCore()
		require.ErrorContains(t, err, name)
		t.Setenv(name, values[name])
	}
	for _, invalid := range []string{"/relative", "ftp://host/path", "https://user:secret@host", "https://host/#fragment", "http://["} {
		t.Setenv("COLLAB_PUBLIC_BASE_URL", invalid)
		_, err := LoadCore()
		require.ErrorContains(t, err, "COLLAB_PUBLIC_BASE_URL")
	}
	t.Setenv("COLLAB_PUBLIC_BASE_URL", values["COLLAB_PUBLIC_BASE_URL"])
	for _, invalid := range []string{"invalid", "0s", "500ms"} {
		t.Setenv("COLLAB_SESSION_TTL", invalid)
		_, err := LoadCore()
		require.ErrorContains(t, err, "COLLAB_SESSION_TTL")
	}
	t.Setenv("WOPI_SESSION_TTL", "")
	_, err = DocumentSessionTTL()
	require.ErrorContains(t, err, "WOPI_SESSION_TTL")
	t.Setenv("WOPI_SESSION_TTL", "8h")
	ttl, err := DocumentSessionTTL()
	require.NoError(t, err)
	require.Equal(t, 8*time.Hour, ttl)
}
