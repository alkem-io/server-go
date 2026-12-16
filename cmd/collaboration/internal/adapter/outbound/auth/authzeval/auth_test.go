package authzeval

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sony/gobreaker/v2"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestCoreAuthorization(t *testing.T) {
	document, actor := uuid.New(), uuid.New()
	for _, test := range []struct {
		name      string
		actor     uuid.UUID
		privilege model.Privilege
		wire      string
		status    int
		body      string
		allowed   bool
		fails     bool
	}{
		{"reader", actor, model.PrivilegeRead, "READ", 200, `{"allowed":true}`, true, false},
		{"anonymous", uuid.Nil, model.PrivilegeRead, "READ", 200, `{"allowed":true}`, true, false},
		{"denied edit", actor, model.PrivilegeUpdateContent, "UPDATE_CONTENT", 403, `{"code":"FORBIDDEN"}`, false, false},
		{"truncated verdict", actor, model.PrivilegeRead, "READ", 200, `{"allowed":true`, false, true},
		{"Core unavailable", actor, model.PrivilegeRead, "READ", 503, `{"code":"UNAVAILABLE"}`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var check app.EntityAuthzCheckRequest
				if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
					t.Error(err)
				}
				requester := test.actor
				if requester == uuid.Nil {
					requester = entity.AnonymousActorID
				}
				if r.URL.Path != "/internal/authz/entity" || check.Entity != document || check.Actor != requester || check.Privilege != test.wire ||
					r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Errorf("wrong Core check: %s %+v", r.URL.Path, check)
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			server.Config.Protocols = new(http.Protocols)
			server.Config.Protocols.SetUnencryptedHTTP2(true)
			server.Start()
			defer server.Close()
			core, err := corehttp.NewFileCoreClient(server.URL, time.Second)
			require.NoError(t, err)
			defer core.Close()
			adapter := New(core, 1, time.Minute, 1)
			for range 2 {
				result, err := adapter.Evaluate(t.Context(), model.Identity{ActorID: &test.actor}, model.DocumentID(document.String()), test.privilege)
				require.Equal(t, test.fails, err != nil)
				require.Equal(t, test.allowed, result.Allowed)
			}
			result, err := adapter.Evaluate(t.Context(), model.Identity{}, model.DocumentID(document.String()), model.PrivilegeRead)
			require.Error(t, err)
			require.False(t, result.Allowed)
		})
	}
}

// TestEvaluateCallerCancellationDoesNotTripTheBreaker: a call that fails because
// the caller's own context ended says nothing about Core, so the breaker every
// admission shares counts it neither as a failure nor as a success. Core errors
// under a live context still open it, even with a cancellation between them.
func TestEvaluateCallerCancellationDoesNotTripTheBreaker(t *testing.T) {
	const (
		slow = iota
		healthy
		failing
	)
	var phase, hits atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch phase.Load() {
		case slow:
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		case healthy:
			_, _ = w.Write([]byte(`{"allowed":true}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"INTERNAL"}`))
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	core, err := corehttp.NewFileCoreClient(server.URL, 5*time.Second)
	require.NoError(t, err)
	defer core.Close()
	adapter := New(core, 3, time.Minute, 1)
	actor := uuid.New()
	document := model.DocumentID(uuid.New().String())
	evaluate := func(ctx context.Context) error {
		_, err := adapter.Evaluate(ctx, model.Identity{ActorID: &actor}, document, model.PrivilegeRead)
		return err
	}

	cancelled := func() {
		phase.Store(slow)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, evaluate(ctx), context.DeadlineExceeded)
	}
	for range 4 {
		cancelled()
	}
	phase.Store(healthy)
	require.NoError(t, evaluate(t.Context()), "caller cancellations opened the breaker")
	require.Equal(t, int32(5), hits.Load())

	coreFails := func() {
		phase.Store(failing)
		require.Error(t, evaluate(t.Context()))
	}
	coreFails()
	coreFails()
	cancelled()
	coreFails()
	err = evaluate(t.Context())
	require.True(t, errors.Is(err, gobreaker.ErrOpenState), "a cancellation between three Core errors kept the breaker closed: %v", err)
	require.Equal(t, int32(9), hits.Load())
}
