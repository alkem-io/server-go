package app

import (
	"errors"
	"fmt"

	"github.com/alkem-io/server-go/internal/domain"
)

// NativeEventMaxBytes bounds one admitted client event: the canonical serialization of the immutable admission-time
// event.
const NativeEventMaxBytes = 65536

// ErrNativeEventTooLarge refuses a write whose client event exceeds NativeEventMaxBytes (Matrix M_TOO_LARGE).
var ErrNativeEventTooLarge = fmt.Errorf("%w: client event exceeds %d bytes", domain.ErrInvalid, NativeEventMaxBytes)

// NativeEventRenderer is the ONE client-event renderer, injected at startup with the configured server name and shared
// with sync delivery. ClientEventBytes is the length of a record's event as admitted: event_id, room_id, sender,
// origin_server_ts, type, content and state_key when applicable; never unsigned data or aggregates.
type NativeEventRenderer interface {
	ClientEventBytes(MessageRecord) (int, error)
}

var errNoNativeEventRenderer = errors.New("native event renderer not installed")

// AdmitNativeEventSize checks a record just inserted by its write transaction, which an error rolls back. A missing
// renderer fails closed.
func AdmitNativeEventSize(r NativeEventRenderer, rec MessageRecord) error {
	if r == nil {
		return errNoNativeEventRenderer
	}
	n, err := r.ClientEventBytes(rec)
	if err != nil {
		return fmt.Errorf("render event %s: %w", rec.ID, err)
	}
	if n > NativeEventMaxBytes {
		return fmt.Errorf("event %s is %d bytes: %w", rec.ID, n, ErrNativeEventTooLarge)
	}
	return nil
}
