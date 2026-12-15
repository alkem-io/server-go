package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const (
	pushActive   = "active"
	pushDisabled = "disabled"
	pushBrowser  = "browser"
	pushNative   = "native"
)

type PushSub struct {
	ID        uuid.UUID
	Transport string
	Status    string
	UserAgent *string
}

type WebPushKeys struct {
	Auth   string `json:"auth"`
	P256DH string `json:"p256dh"`
}

type PushRegistration struct {
	Transport string
	Endpoint  string
	Keys      json.RawMessage
	UserAgent *string
}

type PushTransport struct {
	ID        uuid.UUID
	Class     string
	Status    string
	DeviceCap int32
}

type NotificationWriteTx interface {
	FindPushTransport(context.Context, string) (PushTransport, error)
	OwnedPush(context.Context, uuid.UUID, uuid.UUID) (PushTransport, error)
	BindPush(context.Context, uuid.UUID, PushRegistration, PushTransport) (PushSub, error)
	SetPushStatus(context.Context, uuid.UUID, uuid.UUID, string) error
	DeletePush(context.Context, uuid.UUID, uuid.UUID) error
	TrimPush(context.Context, uuid.UUID, uuid.UUID, PushTransport) error
}

func (s *NotificationService) PushSubscriptions(ctx context.Context) ([]PushSub, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return nil, nil
	}
	return s.Repo.ListPush(ctx, actor.Effective)
}

func (s *NotificationService) SubscribePush(ctx context.Context, input PushRegistration) (PushSub, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return PushSub{}, domain.ErrForbidden
	}
	if strings.TrimSpace(input.Endpoint) == "" || len(input.Endpoint) > 2048 {
		return PushSub{}, domain.ErrInvalid
	}
	var subscription PushSub
	err := s.Repo.WithNotificationWrite(ctx, func(ctx context.Context, tx NotificationWriteTx) error {
		transport, err := tx.FindPushTransport(ctx, input.Transport)
		if err != nil {
			return err
		}
		if err := validatePushRegistration(transport, input); err != nil {
			return err
		}
		subscription, err = tx.BindPush(ctx, actor.Effective, input, transport)
		if err != nil || subscription.Status == pushDisabled {
			return err
		}
		return tx.TrimPush(ctx, actor.Effective, subscription.ID, transport)
	})
	return subscription, err
}

func validatePushRegistration(transport PushTransport, input PushRegistration) error {
	if transport.DeviceCap <= 0 {
		return domain.ErrUnavailable
	}
	switch transport.Class {
	case pushBrowser:
		endpoint, err := url.ParseRequestURI(input.Endpoint)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" {
			return domain.ErrInvalid
		}
		var keys WebPushKeys
		if json.Unmarshal(input.Keys, &keys) != nil || !validWebPushKey(keys.P256DH, 65) || !validWebPushKey(keys.Auth, 16) {
			return domain.ErrInvalid
		}
	case pushNative:
		if len(input.Keys) != 0 {
			return domain.ErrInvalid
		}
	default:
		return domain.ErrInvalid
	}
	return nil
}

func validWebPushKey(key string, size int) bool {
	encoding := base64.RawURLEncoding
	if strings.HasSuffix(key, "=") {
		encoding = base64.URLEncoding
	}
	if len(key) != encoding.EncodedLen(size) {
		return false
	}
	decoded, err := encoding.Strict().DecodeString(key)
	return err == nil && len(decoded) == size
}

func (s *NotificationService) ResetPushBadgeCount(ctx context.Context) error {
	if err := writer(ctx); err != nil {
		return err
	}
	return s.Repo.ResetPushBadgeCount(ctx)
}

func (s *NotificationService) SetPushEnabled(ctx context.Context, id uuid.UUID, enable bool) error {
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return domain.ErrForbidden
	}
	return s.Repo.WithNotificationWrite(ctx, func(ctx context.Context, tx NotificationWriteTx) error {
		device, err := tx.OwnedPush(ctx, actor.Effective, id)
		if err != nil {
			return err
		}
		if device.Class == pushNative && !enable {
			return tx.DeletePush(ctx, actor.Effective, id)
		}
		if device.Class != pushBrowser {
			return domain.ErrInvalid
		}
		if !enable {
			return tx.SetPushStatus(ctx, actor.Effective, id, pushDisabled)
		}
		if device.Status == pushActive {
			return nil
		}
		if device.Status != pushDisabled || device.DeviceCap < 1 {
			return domain.ErrInvalid
		}
		if err := tx.SetPushStatus(ctx, actor.Effective, id, pushActive); err != nil {
			return err
		}
		return tx.TrimPush(ctx, actor.Effective, id, device)
	})
}
