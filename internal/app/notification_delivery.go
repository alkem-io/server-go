package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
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
	// Poll is how often a drain whose pushes still run reads the queue again; zero reads it as a push settles.
	Poll time.Duration
}

// drain is one Drain's running pushes and failures, which only its loop touches.
type drain struct {
	settled  chan error // a push's finish
	running  int
	failures []error
}

// Drain delivers every due notification and returns once nothing is due and no push runs, with every failure. E-mail
// goes in turn; each push delivery is started on its own and sends and finishes itself, so a hung endpoint or a slow
// e-mail holds only its own delivery (the user, 2026-12-30: "(B) Send each push independently.").
func (w NotificationDeliveryWorker) Drain(ctx context.Context) error {
	d := &drain{settled: make(chan error)}
	var due, more bool
	for i := 0; ctx.Err() == nil; i++ {
		if i%100 == 0 {
			if err := w.Store.RecoverNotificationDeliveries(ctx, w.Policy.MaxAgeSeconds); err != nil {
				d.failures = append(d.failures, err)
				break
			}
			due, more = true, true
		}
		var err error
		if due, more, err = w.step(ctx, d, due, more); err != nil {
			d.failures = append(d.failures, err)
			break
		}
		if !due && !more {
			if d.running == 0 {
				break
			}
			w.await(ctx, d)
			due, more = true, true
		}
	}
	for d.running > 0 {
		w.settle(d, <-d.settled)
	}
	return errors.Join(append(d.failures, ctx.Err())...)
}

// step renders the next due digest and claims the next delivery: a push is started on its own, anything else sent in
// turn. A push that settled meanwhile is finished, so a long queue never leaves it to be reclaimed.
func (w NotificationDeliveryWorker) step(ctx context.Context, d *drain, due, more bool) (bool, bool, error) {
	var dueErr, claimErr error
	if due {
		due, dueErr = w.Store.MaterializeDueNotification(ctx, w.Origin)
	}
	if more {
		var delivery NotificationDelivery
		delivery, more, claimErr = w.claim(ctx)
		switch {
		case !more || delivery.State == "suppressed":
		case delivery.Channel == "push":
			d.running++
			go w.sendPush(ctx, delivery, d.settled)
		default:
			claimErr = w.finish(ctx, delivery, w.send(ctx, delivery))
		}
	}
	select {
	case done := <-d.settled:
		w.settle(d, done)
		more = true // its row may be due again
	default:
	}
	return due, more, errors.Join(dueErr, claimErr)
}

// sendPush sends and finishes one push on its own, so a slow e-mail or another push never holds its result.
func (w NotificationDeliveryWorker) sendPush(ctx context.Context, delivery NotificationDelivery, settled chan<- error) {
	settled <- w.finish(ctx, delivery, w.send(ctx, delivery))
}

// await waits for a push to settle, for the poll interval when it is set, or for ctx to end.
func (w NotificationDeliveryWorker) await(ctx context.Context, d *drain) {
	var poll <-chan time.Time
	if w.Poll > 0 {
		poll = time.After(w.Poll)
	}
	select {
	case done := <-d.settled:
		w.settle(d, done)
	case <-poll:
	case <-ctx.Done():
	}
}

func (w NotificationDeliveryWorker) settle(d *drain, err error) {
	d.running--
	if err != nil {
		d.failures = append(d.failures, err)
	}
}

func (w NotificationDeliveryWorker) claim(ctx context.Context) (NotificationDelivery, bool, error) {
	delivery, err := w.Store.ClaimNotificationDelivery(ctx, w.Policy)
	if errors.Is(err, domain.ErrNotFound) {
		return delivery, false, nil
	}
	return delivery, err == nil, err
}

func (w NotificationDeliveryWorker) send(ctx context.Context, delivery NotificationDelivery) error {
	sendCtx, cancel := context.WithTimeout(ctx, NotificationReclaimAge)
	defer cancel()
	return w.Send(sendCtx, delivery)
}

func (w NotificationDeliveryWorker) finish(ctx context.Context, delivery NotificationDelivery, sendErr error) error {
	state, outcome := deliveryResult(delivery.Attempts, w.Policy.Attempts, sendErr)
	var message PushMessage
	if state == "sent" && delivery.Channel == "push" && json.Unmarshal(delivery.Payload, &message) == nil && message.Event == nil &&
		delivery.Purpose == kind.ChatPusherPurpose {
		outcome = new("counts_only") // a read receipt's counts, which no app badge counts
	}
	return w.Store.FinishNotificationDelivery(ctx, delivery, state, outcome)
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
	case errors.Is(err, ErrNotificationPushUnknown): // final; no endpoint took it for sure, one may have
		return "dead_letter", new("outcome_unknown")
	case errors.Is(err, ErrNotificationGivenUp): // final, ahead of a sibling's ended ring
		return "dead_letter", new("exhausted")
	case errors.Is(err, ErrNotificationRingEnded):
		return "suppressed", new("ring_ended")
	case errors.Is(err, ErrNotificationSendUnknown):
		return "sent_unknown", new("outcome_unknown")
	case attempts >= limit && errors.Is(err, ErrNotificationPushDelivered):
		return "sent", nil
	case attempts >= limit && errors.Is(err, ErrNotificationPushUncertain):
		return "dead_letter", new("outcome_unknown")
	case attempts >= limit:
		return "dead_letter", new("exhausted")
	default:
		return "sending", new("provider_failed")
	}
}

type NotificationSender func(ctx context.Context, endpoint, deliveryKey string, keys, payload json.RawMessage) error

var ErrNotificationSendUnknown = errors.New("notification provider outcome unknown")

// ErrNotificationPushDelivered is a push's failure beside an endpoint that took it: it is tried again while claims are
// left, and is sent at the last.
var ErrNotificationPushDelivered = errors.New("notification push failed beside a delivered endpoint")

// ErrNotificationPushUncertain is a push's failure beside an endpoint whose call outcome is unknown: it is tried again
// while claims are left, and ends as unknown, not exhausted.
var ErrNotificationPushUncertain = errors.New("notification push failed beside an unknown outcome")

// ErrNotificationGivenUp is a push whose endpoints used up their calls, or ended, and none took it.
var ErrNotificationGivenUp = errors.New("notification push given up")

// ErrNotificationPushUnknown is a push given up as ErrNotificationGivenUp when an endpoint's answer to a call was never
// known: it may have been shown, so the terminal outcome keeps that apart from a definite failure.
var ErrNotificationPushUnknown = errors.New("notification push given up, outcome unknown")

// PushEndpointProgress is one registration's calls of one push delivery, kept in the claimed row (its destination,
// under the registration's id) so that a later claim neither resends what the endpoint took nor grants it more calls:
// the calls reserved before each was made, those answered, whether an answer was unknown, and the endpoint's end
// (accepted, retired for a gone endpoint, ended for a stopped ring). A reserved call never answered was unknown.
type PushEndpointProgress struct {
	Calls    int    `json:"calls"`
	Answered int    `json:"answered"`
	Unknown  bool   `json:"unknown,omitempty"`
	Outcome  string `json:"outcome,omitempty"`
}

// ErrNotificationRingEnded is a ring's push left unsent because the ring has stopped ringing.
var ErrNotificationRingEnded = errors.New("notification ring ended")

var ErrNotificationEndpointGone = errors.New("notification endpoint gone")
var ErrNotificationEmailBlocked = errors.New("notification email blacklisted")

const IOSPushBadgeWindowDays int32 = 30

type PushMessage struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	Tag   string `json:"tag,omitempty"`
	Badge *int64 `json:"badge,omitempty"`
	// What a configured app's payload and a pusher's gateway name (#264, #265, #375): the one room and event the push
	// concerns, a ring's caller, video intent and end (unix ms), the inbox row it stands for, and whether the recipient's
	// rules sound or highlight it.
	Room         *uuid.UUID `json:"room,omitempty"`
	Event        *uuid.UUID `json:"event,omitempty"`
	Caller       *uuid.UUID `json:"caller,omitempty"`
	Video        bool       `json:"video,omitempty"`
	Expires      *int64     `json:"expires,omitempty"`
	Notification *uuid.UUID `json:"notification_id,omitempty"`
	High         bool       `json:"high,omitempty"`
	// Collapse makes the tag the push's collapse identity on every transport: a chat push's tag is its room, so a device
	// shows one notification per room that updates (the user, 2027-01-02, #450).
	Collapse bool `json:"collapse,omitempty"`
	// Set at the send, for the sender: the delivery's purpose and, for a pusher, its owner's counts.
	Purpose string            `json:"purpose,omitempty"`
	Counts  *MatrixPushCounts `json:"counts,omitempty"`
}

// The push types an app declares it takes (push_types, #455), as a messenger app's payload names them.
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
	Binding     uuid.UUID // new at each registration: the push's progress and feedback name it (#450)
	TransportID uuid.UUID
	Adapter     string
	Class       string
	Endpoint    string
	Keys        json.RawMessage
	App         *string
	Device      *string // the Matrix device it is bound to
	Live        bool    // false when bound to a device that logged out after it registered: retired unsent
}

type NotificationPushFeedback struct {
	ID, Binding   uuid.UUID // the binding the send read: a registration bound again since is kept
	Browser, Gone bool
}
