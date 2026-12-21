package http_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// A failed live-access check answers 503 and says so in the log, with the scope and the size of the question.
func TestLiveAccessRouteLogsAFailedCheck(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	_, handler := httpadapter.LiveAccessRoute(uuid.New(), func(context.Context, domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
		return nil, errors.New("database unavailable")
	})
	body := `{"scope":{"scope":"subtree","id":"` + uuid.NewString() + `"},"pairs":[{"document":"` + uuid.NewString() + `","actor":"` + uuid.NewString() + `"}]}`
	request := httptest.NewRequestWithContext(app.WithRequestLogger(t.Context(), zap.New(core)), http.MethodPost, "/internal/authz/live-access", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	entries := logs.FilterMessage("live access check failed").All()
	require.Len(t, entries, 1)
	require.Equal(t, "subtree", entries[0].ContextMap()["scope"])
	require.EqualValues(t, 1, entries[0].ContextMap()["pairs"])
}

// liveAccessClient serves the live-access route over h2c from a check that answers every pair 'none' and fails the calls
// named in failing (counted from 1); the returned sizes list the pairs of each call.
func liveAccessClient(t *testing.T, failing ...int) (*httpadapter.FileCoreClient, func() []int, *atomic.Int32) {
	t.Helper()
	var mu sync.Mutex
	var sizes []int
	var running, together atomic.Int32 // together is the most calls the core has had at once
	path, handler := httpadapter.LiveAccessRoute(uuid.New(), func(_ context.Context, request domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
		together.Store(max(together.Load(), running.Add(1)))
		defer running.Add(-1)
		time.Sleep(5 * time.Millisecond) // long enough for calls made together to overlap
		mu.Lock()
		sizes = append(sizes, len(request.Pairs))
		call := len(sizes)
		mu.Unlock()
		if slices.Contains(failing, call) {
			return nil, errors.New("database unavailable")
		}
		verdicts := make([]domain.LiveAccessVerdict, len(request.Pairs))
		for i, pair := range request.Pairs {
			verdicts[i] = domain.LiveAccessVerdict{LiveAccessPair: pair, Level: domain.AccessNone}
		}
		return verdicts, nil
	})
	mux := http.NewServeMux()
	mux.HandleFunc(path, handler)
	server := httptest.NewUnstartedServer(mux)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	client, err := httpadapter.NewFileCoreClient(server.URL, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client, func() []int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sizes)
	}, &together
}

func liveAccessRequest(n int) domain.LiveAccessRequest {
	request := domain.LiveAccessRequest{Scope: domain.AccessScope{Kind: "subtree", ID: uuid.New()}}
	for range n {
		request.Pairs = append(request.Pairs, domain.LiveAccessPair{Document: uuid.New(), Actor: uuid.New()})
	}
	return request
}

// A snapshot larger than one batch is asked in fixed batches, one after another, and every pair is answered in one answer.
func TestLiveAccessCarriesASnapshotInBatches(t *testing.T) {
	client, sizes, together := liveAccessClient(t)
	request := liveAccessRequest(250)
	levels, err := client.LiveAccess(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, []int{100, 100, 50}, sizes())
	require.EqualValues(t, 1, together.Load(), "the batches run one after another")
	require.Len(t, levels, 250)
	for _, pair := range request.Pairs {
		require.Equal(t, domain.AccessNone, levels[pair])
	}
}

// A batch that fails leaves its own pairs unchanged, the others are still checked, and the failure is returned.
func TestLiveAccessFailedBatchLeavesItsPairsAndChecksTheOthers(t *testing.T) {
	client, sizes, _ := liveAccessClient(t, 2)
	request := liveAccessRequest(250)
	levels, err := client.LiveAccess(t.Context(), request)
	require.Error(t, err)
	require.Equal(t, []int{100, 100, 50}, sizes())
	for i, pair := range request.Pairs {
		if i >= 100 && i < 200 {
			require.Equal(t, domain.AccessUnchanged, levels[pair], "the failed batch")
		} else {
			require.Equal(t, domain.AccessNone, levels[pair], "pair %d", i)
		}
	}
}

// Once the context has ended no further batch is asked: every remaining pair stays unchanged and the end is returned.
func TestLiveAccessStopsAskingOnceTheContextEnds(t *testing.T) {
	client, sizes, _ := liveAccessClient(t)
	request := liveAccessRequest(250)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	levels, err := client.LiveAccess(ctx, request)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, sizes(), "no batch is asked")
	require.Len(t, levels, 250)
	for _, pair := range request.Pairs {
		require.Equal(t, domain.AccessUnchanged, levels[pair])
	}
}
