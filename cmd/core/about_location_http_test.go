package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/geoapify"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestAboutLocationReconcilesThroughCoreOutbox(t *testing.T) {
	// Serial: starts its own service containers.
	brokerURL := runtimeStartupNATS(t)
	started, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var delftRequests atomic.Int32
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "NL", r.URL.Query().Get("country"))
		switch r.URL.Query().Get("city") {
		case "Delft":
			if delftRequests.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"results":[{"lat":52,"lon":4}]}`)
		case "Rotterdam":
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			_, _ = fmt.Fprint(w, `{"results":[{"lat":51,"lon":4}]}`)
		default:
			t.Error("unexpected geocoding request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer provider.Close()
	endpoint, err := url.Parse(provider.URL)
	require.NoError(t, err)
	var store *postgres.Store
	f := newFileFixture(t, func(_ *app.Services, db *postgres.Store) { store = db })
	core, err := coreServiceActor(t.Context(), store)
	require.NoError(t, err)
	storePoint := func(ctx context.Context, id uuid.UUID, observed json.RawMessage, point app.Coordinates) error {
		err := store.StoreAboutCoordinates(ctx, id, observed, point)
		assert.NoError(t, err)
		if point.Latitude == 51 {
			close(completed)
		}
		return err
	}
	lookup := (geoapify.Client{Endpoint: *endpoint, HTTP: provider.Client(), APIKey: "fixture"}).Geocode
	handler := &app.GeocodingConsumer{Actor: core, Read: func(ctx context.Context, id uuid.UUID) (json.RawMessage, error) {
		location, err := store.AboutLocationToGeocode(ctx, id)
		assert.NoError(t, err)
		return location, err
	}, Store: storePoint, Find: lookup}
	handlers := consumers.Core(t.Context(), t, store)
	handlers[app.GeocodingCapability] = handler
	registry, err := postgres.LoadRegistry(t.Context(), pgscope.New(f.pool), kind.GeneratedMirror(), handlers)
	require.NoError(t, err)
	outbox := coreOutbox{handlers: handlers, deadLetters: store, backoff: []time.Duration{time.Second}}
	for _, binding := range registry.Bindings {
		if binding.Capability == app.GeocodingCapability {
			outbox.bindings = append(outbox.bindings, binding)
		}
	}
	require.Len(t, outbox.bindings, 1)
	edit := func(owner, requester uuid.UUID, mutation string, location map[string]any) fileAnswer {
		return f.do(t, requester, mutation, map[string]any{"id": owner, "location": location})
	}
	const actor = `mutation($id:UUID!,$location:JSON){updateActor(id:$id,about:{location:$location}){id}}`
	const space = `mutation($id:UUID!,$location:JSON){updateSpace(id:$id,about:{location:$location}){id}}`
	require.NotEmpty(t, edit(f.space, f.outsider, space, map[string]any{"city": "Denied", "country": "NL"}).Errors)
	addressEdit := edit(f.space, f.admin, space, map[string]any{"city": "Delft", "country": "NL"})
	require.Empty(t, addressEdit.Errors)
	require.Equal(t, 11, addressEdit.Extensions.SQLQueries, "includes the event-time reporting observation, the space-only check and the stored location read")
	var spaceFacts []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(kind ORDER BY kind) FROM outbox
WHERE aggregate_id=$1 AND kind IN ($2,$3,$4)`, f.space, app.AboutLocationChanged, app.EntityChangedKind, kind.SpaceContentEdited).Scan(&spaceFacts))
	require.Equal(t, []string{app.AboutLocationChanged, app.EntityChangedKind, kind.SpaceContentEdited}, spaceFacts)
	require.Empty(t, edit(f.space, f.admin, space, map[string]any{"city": "Delft"}).Errors)
	require.Empty(t, edit(f.admin, f.admin, actor, map[string]any{"city": "Delft", "country": "NL"}).Errors)
	var events int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind=$1`, app.AboutLocationChanged).Scan(&events))
	require.Equal(t, 2, events)
	logger := zaptest.NewLogger(t)
	broker := testBroker(t, brokerURL)
	coreContext := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	require.NoError(t, serveWithOutbox(coreContext, store, outbox, broker, logger, func(ctx context.Context) error {
		location := func(owner uuid.UUID) string {
			var value json.RawMessage
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT location FROM profile WHERE entity_id=$1`, owner).Scan(&value))
			return string(value)
		}
		const delft = `{"city":"Delft","country":"NL","lat":52,"lng":4}`
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			assert.JSONEq(check, delft, location(f.space))
			assert.JSONEq(check, delft, location(f.admin))
		}, 8*time.Second, 25*time.Millisecond)
		require.Empty(t, edit(f.admin, f.admin, actor, nil).Errors)
		require.Empty(t, edit(f.space, f.admin, space, map[string]any{}).Errors)
		require.Equal(t, []string{"VALIDATION"}, edit(f.admin, f.admin, actor, map[string]any{"city": 5}).codes())
		require.Equal(t, []string{"VALIDATION"}, edit(f.space, f.admin, space, map[string]any{"country": true}).codes())
		require.Equal(t, []string{"VALIDATION"}, edit(f.admin, f.admin, actor, map[string]any{"City": "Rotterdam"}).codes())
		require.Equal(t, []string{"VALIDATION"}, edit(f.space, f.admin, space, map[string]any{"country": "BE", "lat": 52}).codes())
		require.JSONEq(t, delft, location(f.admin))
		require.JSONEq(t, delft, location(f.space))
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=$1`, app.AboutLocationChanged).Scan(&events))
		require.Equal(t, 2, events)
		require.EqualValues(t, 3, delftRequests.Load())
		require.Empty(t, edit(f.space, f.admin, space, map[string]any{"city": "Rotterdam"}).Errors)
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("Rotterdam lookup did not start")
		}
		require.Empty(t, edit(f.space, f.admin, space, map[string]any{"city": nil, "country": nil}).Errors)
		require.JSONEq(t, `{"city":null,"country":null}`, location(f.space))
		close(release)
		select {
		case <-completed:
		case <-time.After(5 * time.Second):
			t.Fatal("Rotterdam lookup did not complete")
		}
		require.JSONEq(t, `{"city":null,"country":null}`, location(f.space))
		return nil
	}))
}
