package service

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	authopen "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/auth/open"
	metainmem "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/metadatastore/inmemory"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

// degradedManager wires a manager over a store that is failing every save.
func degradedManager(t *testing.T, saveDebounce time.Duration) (*Manager, *outageStore, *durabilityMetrics) {
	t.Helper()
	store := newOutageStore()
	metrics := &durabilityMetrics{}
	open := authopen.New()
	cfg := RoomConfig{
		SaveDebounce: saveDebounce,
		IdleTimeout:  10 * time.Second,
		SendBuffer:   256,
	}
	mgr := NewManager(context.Background(), Deps{

		Metadata:   metainmem.New(),
		Checkpoint: store,
		Auth:       open,
		AuthZ:      open,
	}, cfg, metrics, zap.NewNop())
	return mgr, store, metrics
}

// A failed flush means NOT YET DURABLE, which is not the same as DIVERGED: the
// in-memory document is still authoritative and still correct, so the session
// must keep serving and keep retrying. Tearing it down on the first backend blip
// would trade a real outage for a theoretical one.
//
// The load-bearing part is the ordering. The degraded state has to be visible on
// the METRIC surface while everyone is still connected — otherwise the first
// signal an operator gets is users being kicked off. Each sample records how
// many disconnects had happened when it was taken.
func TestDegradedDurabilityKeepsServingAndIsVisibleBeforeAnyDisconnect(t *testing.T) {
	mgr, store, metrics := degradedManager(t, 10*time.Millisecond)

	a := newFakeClient(t)
	a.join(mgr, "degraded", model.ContentTypeMemo)
	a.observeUpdates()
	b := newFakeClient(t)
	b.join(mgr, "degraded", model.ContentTypeMemo)
	b.observeUpdates()

	a.insertText("first ")
	waitFor(t, "flush attempted and reported undurable", func() bool {
		return len(metrics.undurableSamples()) > 0
	})

	// 1. It retries rather than giving up after one failure.
	before := store.saveAttempts()
	a.insertText("second ")
	waitFor(t, "flush retried after a failure", func() bool {
		return store.saveAttempts() > before
	})

	// 2. It keeps serving: b still receives a's edits while the backend is down.
	a.insertText("third ")
	waitFor(t, "edits still propagate while undurable", func() bool {
		return contains(b.text(), "third ")
	})

	// 3. Every degraded sample was emitted while everyone was still connected.
	samples := metrics.undurableSamples()
	if len(samples) == 0 {
		t.Fatal("no DocumentUndurable metric emitted; the degraded window was invisible")
	}
	for i, s := range samples {
		if s.connClosedSoFar != 0 {
			t.Fatalf("undurable sample %d was emitted after %d disconnect(s); the degraded state must be visible BEFORE anyone is disconnected", i, s.connClosedSoFar)
		}
		if s.consecutive <= 0 {
			t.Fatalf("undurable sample %d reported consecutive=%d; the failure count must be carried so an operator can see the trend", i, s.consecutive)
		}
	}

	// 4. Collaborators were told their recent edits are not yet safe, with a
	//    reason that says so rather than a generic error.
	if !hasControlReason(a, model.ControlSaveError, model.ReasonNotYetDurable) {
		t.Fatalf("no save-error control carrying %q; clients cannot distinguish 'not yet saved' from 'lost'", model.ReasonNotYetDurable)
	}

	// 5. Recovery is announced too. A one-way notification leaves clients
	//    believing their work is still at risk after the backend comes back
	//    (both halves).
	store.recover()
	a.insertText("fourth ")
	waitFor(t, "durability restored metric", func() bool { return metrics.restoredCount() > 0 })
	waitFor(t, "clients told their work is safe again", func() bool {
		return hasControlKind(a, model.ControlSaved)
	})

	if _, err := store.LoadCheckpoint(context.Background(), "degraded"); err != nil {
		t.Fatalf("after recovery the document should be durable again: %v", err)
	}
}

// TestAFailingStoreNeverEndsTheRoom: no count of failed flushes ends a room or
// discards its edits. Twenty failed saves in a row leave every member connected
// and told "not yet saved" each time; when the store recovers, the document is
// saved.
func TestAFailingStoreNeverEndsTheRoom(t *testing.T) {
	mgr, store, metrics := degradedManager(t, 5*time.Millisecond)
	t.Cleanup(mgr.Close)
	const doc = "never-given-up"

	a := newFakeClient(t)
	a.join(mgr, doc, model.ContentTypeMemo)
	a.observeUpdates()
	b := newFakeClient(t)
	b.join(mgr, doc, model.ContentTypeMemo)
	b.observeUpdates()

	a.insertText("work that must survive ")
	waitFor(t, "twenty failed saves reported", func() bool { return len(metrics.undurableSamples()) >= 20 })
	for _, c := range []*fakeClient{a, b} {
		if end, _ := c.sessionEnd(); end != nil {
			t.Fatalf("a failing store ended a member: %+v", end)
		}
	}
	samples := metrics.undurableSamples()
	if len(samples) < 20 {
		t.Fatalf("every failure must stay visible: %d undurable samples for at least 20 failed saves", len(samples))
	}
	if last := samples[len(samples)-1]; last.consecutive < 20 {
		t.Fatalf("the consecutive-failure count stopped growing: %+v", last)
	}

	store.recover()
	waitFor(t, "the document saved after recovery", func() bool {
		_, err := store.LoadCheckpoint(context.Background(), doc)
		return err == nil
	})
	if mgr.RoomCount() != 1 {
		t.Fatal("the room ended across the outage")
	}
}

// TestRetryKeepsTheSaveCadence: a failing save is retried at the save debounce,
// never backed off. After ten failures the store recovers and the next save
// lands within a few debounce intervals, not after a backed-off wait.
func TestRetryKeepsTheSaveCadence(t *testing.T) {
	const debounce = 20 * time.Millisecond
	mgr, store, _ := degradedManager(t, debounce)
	t.Cleanup(mgr.Close)
	const doc = "steady-retry"

	a := newFakeClient(t)
	a.join(mgr, doc, model.ContentTypeMemo)
	a.observeUpdates()
	a.insertText("retried ")
	waitFor(t, "ten failed saves", func() bool { return store.saveAttempts() >= 10 })

	store.recover()
	recovered := time.Now()
	waitFor(t, "the save after recovery", func() bool {
		_, err := store.LoadCheckpoint(context.Background(), doc)
		return err == nil
	})
	// The old backoff after ten failures was SaveDebounce<<5 = 640 ms here.
	if waited := time.Since(recovered); waited >= 16*debounce {
		t.Fatalf("the save after recovery took %s, want about one debounce (%s)", waited, debounce)
	}
}

// hasControlReason reports whether the client received a control of the given
// kind carrying the given reason code.
func hasControlReason(c *fakeClient, kind model.ControlKind, reason model.ReadOnlyReason) bool {
	for _, m := range c.controlMessages() {
		if m.Kind == kind && m.Reason == reason {
			return true
		}
	}
	return false
}
