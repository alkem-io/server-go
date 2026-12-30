package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const NotificationReclaimAge = 600 * time.Second

type NotificationDelivery struct {
	OutboxID       int64           `json:"-"`
	Recipient      *uuid.UUID      `json:"recipient_id"`
	DestinationKey string          `json:"-"`
	Purpose        string          `json:"purpose"`
	Channel        string          `json:"channel"`
	State          string          `json:"-"`
	Attempts       int16           `json:"-"`
	Destination    json.RawMessage `json:"destination"`
	Payload        json.RawMessage `json:"payload"`
}

func (d NotificationDelivery) ProviderKey() string {
	return fmt.Sprintf("%d:%d:%s%d:%s%d:%s", d.OutboxID, len(d.Purpose), d.Purpose,
		len(d.DestinationKey), d.DestinationKey, len(d.Channel), d.Channel)
}

type NotificationDeliveryStore interface {
	RecoverNotificationDeliveries(context.Context, int32) error
	MaterializeDueNotification(context.Context, string) (bool, error)
	ClaimNotificationDelivery(context.Context, NotificationDeliveryPolicy) (NotificationDelivery, error)
	FinishNotificationDelivery(context.Context, NotificationDelivery, string, *string) error
}

type NotificationDeliveryPolicy struct {
	Attempts      int16 `json:"attempts"`
	MaxAgeSeconds int32 `json:"delivery_max_age_seconds"`
}

type NotificationDeliveryWorker struct {
	Store  NotificationDeliveryStore
	Send   func(context.Context, NotificationDelivery) error
	Policy NotificationDeliveryPolicy
	Origin string
	// Poll is how often a drain whose sends still run reads the queue again; zero reads it as each send settles only.
	Poll time.Duration
}

// Drain delivers every due notification. Each claimed push is sent and finished on its own, so a slow provider or a
// person's push gateway delays no other delivery (seed 2026-12-29, #450): while pushes run, the queue is read again as
// each settles and every Poll. E-mail and in-app go one at a time, as our own relay is no stalling third party and a
// burst must not open a connection per message (seed 2026-12-29). It returns once nothing is due and no send runs, with
// every failure.
func (w NotificationDeliveryWorker) Drain(ctx context.Context) error {
	flight := inFlight{settled: make(chan struct{}, 1)}
	err := w.drain(ctx, &flight)
	flight.sends.Wait()
	return errors.Join(append(flight.failures, err)...)
}

func (w NotificationDeliveryWorker) drain(ctx context.Context, flight *inFlight) error {
	var due, more bool
	for i := 0; ctx.Err() == nil; i++ {
		if i%100 == 0 {
			if err := w.Store.RecoverNotificationDeliveries(ctx, w.Policy.MaxAgeSeconds); err != nil {
				return err
			}
			due, more = true, true
		}
		var dueErr, claimErr error
		if due {
			due, dueErr = w.Store.MaterializeDueNotification(ctx, w.Origin)
		}
		if more {
			more, claimErr = w.sendNext(ctx, flight)
		}
		if err := errors.Join(dueErr, claimErr); err != nil {
			return err
		}
		if !due && !more {
			if !flight.wait(ctx, w.Poll) {
				return nil
			}
			due, more = true, true
		}
	}
	return ctx.Err()
}

// DeliverNext claims the next due delivery, sends it and records its result; false when none is due.
func (w NotificationDeliveryWorker) DeliverNext(ctx context.Context) (bool, error) {
	delivery, claimed, err := w.claim(ctx)
	if !claimed || delivery.State == "suppressed" {
		return claimed, err
	}
	return true, w.deliver(ctx, delivery)
}

// sendNext claims the next due delivery and sends it, a push on its own; false when none is due.
func (w NotificationDeliveryWorker) sendNext(ctx context.Context, flight *inFlight) (bool, error) {
	delivery, claimed, err := w.claim(ctx)
	if !claimed || delivery.State == "suppressed" {
		return claimed, err
	}
	flight.start()
	if delivery.Channel != "push" {
		w.sendAlone(ctx, flight, delivery)
		return true, nil
	}
	go w.sendAlone(ctx, flight, delivery)
	return true, nil
}

// sendAlone delivers a claimed delivery and settles it in the drain's in-flight set.
func (w NotificationDeliveryWorker) sendAlone(ctx context.Context, flight *inFlight, delivery NotificationDelivery) {
	defer flight.sends.Done()
	flight.done(w.deliver(ctx, delivery))
}

func (w NotificationDeliveryWorker) claim(ctx context.Context) (NotificationDelivery, bool, error) {
	delivery, err := w.Store.ClaimNotificationDelivery(ctx, w.Policy)
	if errors.Is(err, domain.ErrNotFound) {
		return delivery, false, nil
	}
	return delivery, err == nil, err
}

func (w NotificationDeliveryWorker) deliver(ctx context.Context, delivery NotificationDelivery) error {
	sendCtx, cancel := context.WithTimeout(ctx, NotificationReclaimAge)
	sendErr := w.Send(sendCtx, delivery)
	cancel()
	state, outcome := deliveryResult(delivery.Attempts, w.Policy.Attempts, sendErr)
	return w.Store.FinishNotificationDelivery(ctx, delivery, state, outcome)
}

// inFlight is a drain's running sends and their failures.
type inFlight struct {
	sync.Mutex
	sends    sync.WaitGroup
	running  int
	failures []error
	settled  chan struct{}
}

func (f *inFlight) start() {
	f.sends.Add(1)
	f.Lock()
	f.running++
	f.Unlock()
}

func (f *inFlight) done(err error) {
	f.Lock()
	f.running--
	if err != nil {
		f.failures = append(f.failures, err)
	}
	f.Unlock()
	select {
	case f.settled <- struct{}{}:
	default:
	}
}

// wait is false when no send runs; otherwise it returns once a send settles, poll passes (when set) or ctx ends.
func (f *inFlight) wait(ctx context.Context, poll time.Duration) bool {
	f.Lock()
	running := f.running
	f.Unlock()
	if running == 0 {
		return false
	}
	var tick <-chan time.Time
	if poll > 0 {
		timer := time.NewTimer(poll)
		defer timer.Stop()
		tick = timer.C
	}
	select {
	case <-f.settled:
	case <-tick:
	case <-ctx.Done():
	}
	return true
}

func deliveryResult(attempts, limit int16, err error) (string, *string) {
	switch {
	case err == nil:
		return "sent", nil
	case errors.Is(err, domain.ErrNotFound):
		return "suppressed", new("source_or_actor_erased")
	case errors.Is(err, ErrNotificationEndpointGone):
		return "suppressed", new("endpoint_gone")
	case errors.Is(err, ErrNotificationEmailBlocked):
		return "suppressed", new("email_blacklisted")
	case errors.Is(err, ErrNotificationSendUnknown): // before ring_ended: another registration may have got the ring
		return "sent_unknown", new("outcome_unknown")
	case errors.Is(err, ErrNotificationRingEnded):
		return "suppressed", new("ring_ended")
	case attempts >= limit:
		return "dead_letter", new("exhausted")
	default:
		return "sending", new("provider_failed")
	}
}

type NotificationSender func(ctx context.Context, endpoint, deliveryKey string, keys, payload json.RawMessage) error

var ErrNotificationSendUnknown = errors.New("notification provider outcome unknown")

var ErrNotificationEndpointGone = errors.New("notification endpoint gone")
var ErrNotificationEmailBlocked = errors.New("notification email blacklisted")

// ErrNotificationRingEnded is a ring's push left unsent because the ring has stopped ringing.
var ErrNotificationRingEnded = errors.New("notification ring ended")

const IOSPushBadgeWindowDays int32 = 30

type PushMessage struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	Tag   string `json:"tag,omitempty"`
	Badge *int64 `json:"badge,omitempty"`
	// What a configured push app's payload names (#264, #265): the room and message the push concerns, its purpose, and
	// a ringing call's caller. Registrations without an app receive none of it.
	Room       *uuid.UUID `json:"room,omitempty"`
	Event      *uuid.UUID `json:"event,omitempty"`
	Purpose    string     `json:"purpose,omitempty"`
	Caller     *uuid.UUID `json:"caller,omitempty"`
	CallerName string     `json:"caller_name,omitempty"`
	Video      bool       `json:"video,omitempty"`
	Expires    *int64     `json:"expires,omitempty"` // when a ring stops ringing (unix ms): its push is not delivered after
	// Notification is the inbox row an activity push's notice created, which a messenger app fetches by node(id)
	// (messaging-app, 2026-12-30); none for a digest of several notices.
	Notification *uuid.UUID `json:"notification,omitempty"`
	// Priority is a Matrix pusher's push priority: high for an event its rules sound or highlight, else low; Counts are
	// its owner's counts at the send (#375).
	Priority string            `json:"prio,omitempty"`
	Counts   *MatrixPushCounts `json:"counts,omitempty"`
}

// The push types a push app declares it takes (push_types, #455), as a messenger app's payload names them.
const (
	PushTypeMessage  = "message"
	PushTypeActivity = "activity"
	PushTypeCall     = "call"
)

// Type is the push's type: a ring is a call, a push naming a room a message, anything else activity.
func (m PushMessage) Type() string {
	switch {
	case m.Caller != nil:
		return PushTypeCall
	case m.Room != nil:
		return PushTypeMessage
	}
	return PushTypeActivity
}

type NotificationAddress struct {
	Address string `json:"address"`
}

type NotificationPushTarget struct {
	ID          uuid.UUID
	TransportID uuid.UUID
	Adapter     string
	Class       string
	Endpoint    string
	Keys        json.RawMessage
	App         *string
	Device      *string // the Matrix device it is bound to
	Live        bool    // false when bound to a device that logged out: never sent to, retired as gone
}

type NotificationPushFeedback struct {
	ID          uuid.UUID `json:"id"`
	TransportID uuid.UUID `json:"transport_id"`
	Browser     bool      `json:"browser"`
	Gone        bool      `json:"gone"`
	Device      *string   `json:"device_id"` // the device binding the send read; a retirement keeps a row re-bound since
}
