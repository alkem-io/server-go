package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
}

func (w NotificationDeliveryWorker) Drain(ctx context.Context) error {
	var due, delivery bool
	for i := 0; ctx.Err() == nil; i++ {
		if i%100 == 0 {
			if err := w.Store.RecoverNotificationDeliveries(ctx, w.Policy.MaxAgeSeconds); err != nil {
				return err
			}
			due, delivery = true, true
		}
		var dueErr, deliveryErr error
		if due {
			due, dueErr = w.Store.MaterializeDueNotification(ctx, w.Origin)
		}
		if delivery {
			delivery, deliveryErr = w.DeliverNext(ctx)
		}
		if err := errors.Join(dueErr, deliveryErr); err != nil || !due && !delivery {
			return err
		}
	}
	return ctx.Err()
}

func (w NotificationDeliveryWorker) DeliverNext(ctx context.Context) (bool, error) {
	delivery, err := w.Store.ClaimNotificationDelivery(ctx, w.Policy)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil || delivery.State == "suppressed" {
		return err == nil, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, NotificationReclaimAge)
	sendErr := w.Send(sendCtx, delivery)
	cancel()
	state, outcome := deliveryResult(delivery.Attempts, w.Policy.Attempts, sendErr)
	return true, w.Store.FinishNotificationDelivery(ctx, delivery, state, outcome)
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
	// Priority is a Matrix pusher's push priority: high for an event its rules sound or highlight, else low; Counts are
	// its owner's counts at the send (#375).
	Priority string            `json:"prio,omitempty"`
	Counts   *MatrixPushCounts `json:"counts,omitempty"`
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
