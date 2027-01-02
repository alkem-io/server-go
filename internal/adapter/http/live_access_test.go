package http_test

import (
	"context"
	"errors"
	"maps"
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

// liveAccessCore is the live-access route served over h2c from a check that answers every pair 'none'. It records what
// each call carried and whether two calls were ever in flight at once.
type liveAccessCore struct {
	mu         sync.Mutex
	calls      [][]domain.LiveAccessPair
	running    atomic.Int32
	overlapped atomic.Bool
}

func (c *liveAccessCore) batches() [][]domain.LiveAccessPair {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func (c *liveAccessCore) sizes() []int {
	batches := c.batches()
	sizes := make([]int, 0, len(batches))
	for _, batch := range batches {
		sizes = append(sizes, len(batch))
	}
	return sizes
}

// liveAccessClient serves the route and returns a client whose requests end with their caller's context. Each call takes
// 5 ms, long enough for calls made together to overlap, and then answers according to its number, counted from 1: the
// calls in failing answer 503 and the calls in silent never answer before the caller gives up.
func liveAccessClient(t *testing.T, failing, silent []int) (*httpadapter.FileCoreClient, *liveAccessCore) {
	t.Helper()
	core := &liveAccessCore{}
	path, handler := httpadapter.LiveAccessRoute(uuid.New(), func(ctx context.Context, request domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
		if core.running.Add(1) > 1 {
			core.overlapped.Store(true)
		}
		defer core.running.Add(-1)
		time.Sleep(5 * time.Millisecond)
		core.mu.Lock()
		core.calls = append(core.calls, slices.Clone(request.Pairs))
		call := len(core.calls)
		core.mu.Unlock()
		if slices.Contains(silent, call) {
			<-ctx.Done() // the client gives up and drops the connection
			return nil, ctx.Err()
		}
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
	client, err := httpadapter.NewFileCoreClient(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client, core
}

// answeredLevels asks through LiveAccessEach and gives every pair a level: unchanged for the pairs no batch answered.
func answeredLevels(ctx context.Context, client *httpadapter.FileCoreClient, request domain.LiveAccessRequest,
) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
	levels := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(request.Pairs))
	for _, pair := range request.Pairs {
		levels[pair] = domain.AccessUnchanged
	}
	err := client.LiveAccessEach(ctx, request, func(_ context.Context, answered map[domain.LiveAccessPair]domain.LiveAccessLevel) {
		maps.Copy(levels, answered)
	})
	return levels, err
}

// liveAccessRequest is a snapshot of 250 pairs, every one a different document and actor: three batches.
func liveAccessRequest() domain.LiveAccessRequest {
	request := domain.LiveAccessRequest{Scope: domain.AccessScope{Kind: "subtree", ID: uuid.New()}}
	for range 250 {
		request.Pairs = append(request.Pairs, domain.LiveAccessPair{Document: uuid.New(), Actor: uuid.New()})
	}
	return request
}

// A snapshot larger than one batch is asked in fixed batches, one after another, and every pair is answered in one answer.
func TestLiveAccessCarriesASnapshotInBatches(t *testing.T) {
	client, core := liveAccessClient(t, nil, nil)
	request := liveAccessRequest()
	levels, err := answeredLevels(t.Context(), client, request)
	require.NoError(t, err)
	require.Equal(t, []int{100, 100, 50}, core.sizes())
	require.False(t, core.overlapped.Load(), "the batches run one after another")
	require.Len(t, levels, 250)
	for _, pair := range request.Pairs {
		require.Equal(t, domain.AccessNone, levels[pair])
	}
}

// The pairs of a document travel together: callers hold their pairs in no order, and batches cut from that order would each
// carry a few pairs of every document, so Core would read each document once per batch instead of once.
func TestLiveAccessAsksThePairsOfADocumentTogether(t *testing.T) {
	client, core := liveAccessClient(t, nil, nil)
	request := domain.LiveAccessRequest{Scope: domain.AccessScope{Kind: "subtree", ID: uuid.New()}}
	documents := make([]uuid.UUID, 10)
	for i := range documents {
		documents[i] = uuid.New()
	}
	for range 100 { // ten documents, each with a hundred actors, held actor by actor: every ten pairs name ten documents
		for _, document := range documents {
			request.Pairs = append(request.Pairs, domain.LiveAccessPair{Document: document, Actor: uuid.New()})
		}
	}
	asked := slices.Clone(request.Pairs)
	levels, err := answeredLevels(t.Context(), client, request)
	require.NoError(t, err)
	require.Len(t, levels, 1000)
	batches := core.batches()
	require.Len(t, batches, 10)
	for _, batch := range batches {
		for _, pair := range batch {
			require.Equal(t, batch[0].Document, pair.Document, "a batch carries one document")
		}
	}
	require.Equal(t, asked, request.Pairs, "the caller's pairs are not reordered")
}

// A batch Core answers with a failure leaves its own pairs unchanged, the others are still checked, and the failure is returned.
func TestLiveAccessFailedBatchLeavesItsPairsAndChecksTheOthers(t *testing.T) {
	client, core := liveAccessClient(t, []int{2}, nil)
	request := liveAccessRequest()
	levels, err := answeredLevels(t.Context(), client, request)
	require.Error(t, err)
	require.Equal(t, []int{100, 100, 50}, core.sizes())
	failed := map[domain.LiveAccessPair]bool{}
	for _, pair := range core.batches()[1] {
		failed[pair] = true
	}
	require.Len(t, failed, 100)
	for _, pair := range request.Pairs {
		if failed[pair] {
			require.Equal(t, domain.AccessUnchanged, levels[pair], "the failed batch")
		} else {
			require.Equal(t, domain.AccessNone, levels[pair])
		}
	}
}

// A batch Core does not answer at all ends the asking: the next batch would wait as long for the same silence, so it is
// not asked, its pairs stay unchanged and the silence is returned.
func TestLiveAccessStopsAskingAfterABatchCoreDoesNotAnswer(t *testing.T) {
	client, core := liveAccessClient(t, nil, []int{2})
	request := liveAccessRequest()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) // the caller's deadline ends the silent batch
	defer cancel()
	levels, err := answeredLevels(ctx, client, request)
	require.Error(t, err)
	require.Equal(t, []int{100, 100}, core.sizes(), "the third batch is not asked")
	answered := map[domain.LiveAccessPair]bool{}
	for _, pair := range core.batches()[0] {
		answered[pair] = true
	}
	for _, pair := range request.Pairs {
		if answered[pair] {
			require.Equal(t, domain.AccessNone, levels[pair])
		} else {
			require.Equal(t, domain.AccessUnchanged, levels[pair])
		}
	}
}

// Each batch's verdicts are handed over as soon as the batch is answered, before the next batch is asked: a batch that then
// stalls holds back none of the earlier ones.
func TestLiveAccessEachHandsOverABatchBeforeAskingTheNext(t *testing.T) {
	client, core := liveAccessClient(t, nil, []int{2})
	request := liveAccessRequest()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) // the caller's deadline ends the silent batch
	defer cancel()
	var handed, askedWhenHanded []int
	err := client.LiveAccessEach(ctx, request, func(_ context.Context, levels map[domain.LiveAccessPair]domain.LiveAccessLevel) {
		handed, askedWhenHanded = append(handed, len(levels)), append(askedWhenHanded, len(core.sizes()))
	})
	require.Error(t, err)
	require.Equal(t, []int{100}, handed, "the answered batch, and none for the silent one")
	require.Equal(t, []int{1}, askedWhenHanded, "handed over before the second batch was asked")
}

// Once the context has ended no further batch is asked: every remaining pair stays unchanged and the end is returned.
func TestLiveAccessStopsAskingOnceTheContextEnds(t *testing.T) {
	client, core := liveAccessClient(t, nil, nil)
	request := liveAccessRequest()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	levels, err := answeredLevels(ctx, client, request)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, core.sizes(), "no batch is asked")
	require.Len(t, levels, 250)
	for _, pair := range request.Pairs {
		require.Equal(t, domain.AccessUnchanged, levels[pair])
	}
}
