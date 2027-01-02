package service

import (
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

// Durability state machine.
//
//	clean      no unsaved changes
//	dirty      unsaved changes, flush armed
//	undurable  flush failing, STILL SERVING, retrying at the save debounce
//
// The governing distinction is that a failed flush means NOT YET DURABLE, which
// is not the same as DIVERGED. The in-memory document remains authoritative and
// correct, so the session keeps serving and retries; invalidation is reserved for
// state that has actually moved out from under us. Tearing a healthy session down
// over a backend outage would discard edits the next retry could still save.
//
// No count of failures ends the room: it retries for as long as it lives, and
// every failure is visible as it happens — logged, counted, and told to the
// collaborators as "not yet saved".

// onFlushSucceeded records a durable save, clearing any undurable state.
func (r *Room) onFlushSucceeded() {
	if r.flushFailures == 0 {
		return
	}
	r.logger.Info("durability restored",
		zap.String("doc", string(r.id)),
		zap.Int("failed_flushes", r.flushFailures),
		zap.Duration("undurable_for", r.undurableFor()))
	r.flushFailures = 0
	r.undurableSince = time.Time{}
	r.metrics.DocumentDurabilityRestored(string(r.id))
	// The restore half — telling collaborators their work is safe again — is
	// carried by persist's own unconditional `saved` broadcast, which runs
	// immediately after this. Emitting one here too sent the client TWO identical
	// frames with the same version on every recovery, so anything counting saves
	// double-counted exactly when it was already reporting an incident.
	//
	// The transition is what the client reads: save-error, then saved.
}

// onFlushFailed records a failed save. The document stays dirty and keeps
// serving; the run loop retries it at the save debounce.
func (r *Room) onFlushFailed(err error) {
	r.flushFailures++
	if r.undurableSince.IsZero() {
		r.undurableSince = time.Now()
	}
	undurable := r.undurableFor()

	// Every outstanding request gets a correlated failure. The save did not
	// happen, so a pending barrier must never be left to time out — silence would
	// be indistinguishable from "still working".
	r.failBarriers("the document could not be persisted")
	r.metrics.SnapshotFailed()
	// Emitted on EVERY failure: the degraded window must be visible for as long as
	// it lasts, not only once.
	r.metrics.DocumentUndurable(string(r.id), r.flushFailures, undurable)

	r.logger.Warn("flush failed; document is not yet durable, retrying",
		zap.String("doc", string(r.id)),
		zap.Int("consecutive", r.flushFailures),
		zap.Duration("undurable_for", undurable),
		zap.Error(err))
	// Keep serving. Tell collaborators their recent edits are not yet safe.
	r.broadcastControl(model.ControlMessage{
		Kind:   model.ControlSaveError,
		Reason: model.ReasonNotYetDurable,
		Error:  "recent edits are not yet saved; retrying",
	})
}

// undurableFor reports how long the document has been failing to persist.
func (r *Room) undurableFor() time.Duration {
	if r.undurableSince.IsZero() {
		return 0
	}
	return time.Since(r.undurableSince)
}
