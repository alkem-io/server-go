package matrixclient

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func startupWriteFixture() (*Auth, *SendHandler, *StateHandler) {
	auth, _ := newAuthFixture()
	ids := MatrixIDs{Server: "example.test"}
	send := &SendHandler{Messages: &sendMessages{}, IDs: ids, Logger: auth.Logger, MaxRequestBytes: 1 << 20}
	state := &StateHandler{Messages: &stateWriter{}, IDs: ids, Logger: auth.Logger, MaxRequestBytes: 1 << 20,
		ReceiptKinds: map[string]uuid.UUID{"m.read": uuid.New(), "m.read.private": uuid.New(), "m.fully_read": uuid.New()},
		Typing:       &app.NativeTypingService{Repository: &typingPolicy{allowed: true}, Store: &typingStore{}},
	}
	return auth, send, state
}

func TestWriteRouteStartupRejectsIncompleteWiring(t *testing.T) {
	auth, send, state := startupWriteFixture()
	require.NoError(t, ValidateWriteRoutes(auth, send, state))
	require.Error(t, ValidateWriteRoutes(nil, send, state))
	require.Error(t, ValidateWriteRoutes(auth, nil, state))
	require.Error(t, ValidateWriteRoutes(auth, send, nil))
	for _, tc := range []struct {
		name   string
		remove func(*Auth, *SendHandler, *StateHandler)
	}{
		{"provider", func(a *Auth, _ *SendHandler, _ *StateHandler) { a.Provider = nil }},
		{"grants", func(a *Auth, _ *SendHandler, _ *StateHandler) { a.Grants = nil }},
		{"resolver", func(a *Auth, _ *SendHandler, _ *StateHandler) { a.Resolve = nil }},
		{"auth logger", func(a *Auth, _ *SendHandler, _ *StateHandler) { a.Logger = nil }},
		{"send writer", func(_ *Auth, h *SendHandler, _ *StateHandler) { h.Messages = nil }},
		{"send logger", func(_ *Auth, h *SendHandler, _ *StateHandler) { h.Logger = nil }},
		{"send codec", func(_ *Auth, h *SendHandler, _ *StateHandler) { h.IDs = MatrixIDs{} }},
		{"send limit", func(_ *Auth, h *SendHandler, _ *StateHandler) { h.MaxRequestBytes = 0 }},
		{"negative send limit", func(_ *Auth, h *SendHandler, _ *StateHandler) { h.MaxRequestBytes = -1 }},
		{"state writer", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.Messages = nil }},
		{"state logger", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.Logger = nil }},
		{"state codec", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.IDs = MatrixIDs{} }},
		{"state limit", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.MaxRequestBytes = 0 }},
		{"negative state limit", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.MaxRequestBytes = -1 }},
		{"receipt map", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.ReceiptKinds = nil }},
		{"public receipt", func(_ *Auth, _ *SendHandler, h *StateHandler) { delete(h.ReceiptKinds, "m.read") }},
		{"private receipt", func(_ *Auth, _ *SendHandler, h *StateHandler) { delete(h.ReceiptKinds, "m.read.private") }},
		{"fully read", func(_ *Auth, _ *SendHandler, h *StateHandler) { delete(h.ReceiptKinds, "m.fully_read") }},
		{"typing", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.Typing = nil }},
		{"typing policy", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.Typing.Repository = nil }},
		{"typing store", func(_ *Auth, _ *SendHandler, h *StateHandler) { h.Typing.Store = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth, send, state := startupWriteFixture()
			tc.remove(auth, send, state)
			require.Error(t, ValidateWriteRoutes(auth, send, state))
		})
	}
}
