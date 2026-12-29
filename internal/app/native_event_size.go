package app

import (
	"errors"
	"fmt"

	"github.com/alkem-io/server-go/internal/domain"
)

// NativeEventMaxBytes bounds one admitted client event: the canonical serialization of the immutable admission-time
// event. It is the Matrix protocol maximum ("The complete event MUST NOT be larger than 65536 bytes"), which every
// Matrix client may assume when it holds an event.
const NativeEventMaxBytes = 65536

// NativeEventTooLarge refuses a write whose client event exceeds NativeEventMaxBytes (Matrix M_TOO_LARGE).
type NativeEventTooLarge struct{ Bytes int }

func (e *NativeEventTooLarge) Error() string {
	return fmt.Sprintf("event is %d bytes, maximum is %d (Matrix event size limit)", e.Bytes, NativeEventMaxBytes)
}

func (e *NativeEventTooLarge) Unwrap() error { return domain.ErrInvalid }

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
		return &NativeEventTooLarge{Bytes: n}
	}
	return nil
}
