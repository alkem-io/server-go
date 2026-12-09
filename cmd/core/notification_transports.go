package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/adapter/smtp"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

type notificationTransports struct {
	store   *postgres.Store
	senders map[string]app.NotificationSender
	origin  string

	supportEmail string
	blocksEmail  func(context.Context, string) (bool, error)
}

func notificationDeliveryWorker(ctx context.Context, store *postgres.Store, bindings []kind.Binding, providers config.NotificationProviders, publicKey *string, origin string, blocksEmail func(context.Context, string) (bool, error)) (*app.NotificationDeliveryWorker, error) {
	var sources []string
	for _, binding := range bindings {
		if binding.Owner == "core" && binding.Capability == app.NotificationCapability {
			sources = append(sources, binding.Kind)
		}
	}
	if len(sources) == 0 {
		return nil, nil
	}
	channels, err := store.NotificationChannels(ctx, sources)
	if err != nil {
		return nil, err
	}
	transports, err := loadNotificationTransports(ctx, store, providers, publicKey, blocksEmail)
	if err != nil {
		return nil, err
	}
	if err := transports.validate(ctx, channels); err != nil {
		return nil, err
	}
	transports.origin = strings.TrimRight(origin, "/")
	return &app.NotificationDeliveryWorker{Store: store, Send: transports.send, Origin: transports.origin}, nil
}

func (s notificationTransports) validate(ctx context.Context, channels map[string]bool) error {
	if channels["email"] && s.senders["smtp"] == nil {
		return logging.Diagnostic("active notification email requires SMTP configuration")
	}
	if channels[kind.PlatformSupportDestination] && s.supportEmail == "" {
		return logging.Diagnostic("active notification support fallback requires core.notifications.organization_invitations.support_email")
	}
	if !channels["push"] {
		return nil
	}
	adapters, err := s.store.NotificationPushAdapters(ctx)
	if err != nil {
		return err
	}
	configured := false
	for _, adapter := range adapters {
		sender, known := s.senders[adapter]
		if !known {
			return fmt.Errorf("notification push adapter %q: %w", adapter, domain.ErrKindUnbound)
		}
		configured = configured || sender != nil
	}
	if !configured {
		return logging.Diagnostic("active notification push requires a configured sender")
	}
	return nil
}

func loadNotificationTransports(ctx context.Context, store *postgres.Store, providers config.NotificationProviders, publicKey *string, blocksEmail func(context.Context, string) (bool, error)) (notificationTransports, error) {
	s := notificationTransports{store: store, supportEmail: providers.SupportEmail, blocksEmail: blocksEmail, senders: map[string]app.NotificationSender{
		"smtp": nil, "webpush": nil, "apns": nil, "fcm": nil,
	}}
	if providers.SMTP.Address != "" {
		s.senders["smtp"] = smtp.Sender(providers.SMTP).Send
	}
	if publicKey != nil && providers.WebPush.Subject != "" && providers.WebPush.PrivateKey != "" {
		s.senders["webpush"] = (push.WebPush{Client: http.DefaultClient, Subscriber: providers.WebPush.Subject,
			PublicKey: *publicKey, PrivateKey: providers.WebPush.PrivateKey}).Send
	}
	if a := providers.APNs; len(a.Key) > 0 {
		sender, err := push.NewAPNs(http.DefaultClient, a.Endpoint, a.Topic, a.Team, a.KeyID, a.Key)
		if err != nil {
			return s, err
		}
		s.senders["apns"] = sender.Send
	}
	if f := providers.FCM; len(f.ServiceAccount) > 0 {
		tokens, err := push.FCMServiceAccount(ctx, f.ServiceAccount)
		if err != nil {
			return s, err
		}
		s.senders["fcm"] = (push.FCM{Client: http.DefaultClient, Endpoint: "https://fcm.googleapis.com", Project: f.Project, Tokens: tokens}).Send
	}
	return s, nil
}

func (s notificationTransports) send(ctx context.Context, row app.NotificationDelivery) error {
	if row.Channel == "push" {
		return s.sendPush(ctx, row)
	}
	if resolve := kind.NotificationAttemptForKey(row.DestinationKey); resolve != nil {
		address, payload, err := resolve(ctx, row.OutboxID, s.origin, s.store)
		if err != nil {
			return err
		}
		return s.sendTo(ctx, "smtp", address, row.ProviderKey(), nil, payload)
	}
	if row.DestinationKey == kind.PlatformSupportDestination {
		return s.sendTo(ctx, "smtp", s.supportEmail, row.ProviderKey(), nil, row.Payload)
	}
	var target app.NotificationAddress
	_ = json.Unmarshal(row.Destination, &target)
	return s.sendTo(ctx, "smtp", target.Address, row.ProviderKey(), nil, row.Payload)
}

func (s notificationTransports) sendPush(ctx context.Context, row app.NotificationDelivery) error {
	targets, err := s.store.NotificationPushTargets(ctx, *row.Recipient)
	if err != nil {
		return err
	}
	apnsPayload := row.Payload
	if slices.ContainsFunc(targets, func(target app.NotificationPushTarget) bool { return target.Adapter == "apns" }) {
		badge, err := s.store.NotificationPushBadge(ctx, *row.Recipient)
		if err != nil {
			app.RequestLogger(ctx).Warn("iOS push badge lookup failed", zap.Stringer("recipientID", *row.Recipient), zap.Error(err))
		} else {
			var message app.PushMessage
			if json.Unmarshal(row.Payload, &message) == nil {
				message.Badge = &badge
				apnsPayload, _ = json.Marshal(message)
			}
		}
	}
	var failures error
	var feedback []app.NotificationPushFeedback
	delivered := false
	key := row.ProviderKey()
	for _, target := range targets {
		payload := row.Payload
		if target.Adapter == "apns" {
			payload = apnsPayload
		}
		err := s.sendTo(ctx, target.Adapter, target.Endpoint, key, target.Keys, payload)
		gone := errors.Is(err, app.ErrNotificationEndpointGone)
		browser := target.Class == "browser"
		if gone || (browser && err == nil) {
			feedback = append(feedback, app.NotificationPushFeedback{ID: target.ID, TransportID: target.TransportID, Browser: browser, Gone: gone})
		} else {
			failures = errors.Join(failures, err)
		}
		delivered = delivered || err == nil
	}
	if len(feedback) > 0 {
		if err := s.store.RecordNotificationPush(ctx, *row.Recipient, feedback); err != nil {
			app.RequestLogger(ctx).Warn("push device update failed", zap.Stringer("recipientID", *row.Recipient), zap.Error(err))
		}
	}
	if delivered {
		return nil
	}
	if failures != nil {
		return failures
	}
	return app.ErrNotificationEndpointGone
}

func (s notificationTransports) sendTo(ctx context.Context, transport, endpoint, key string, keys, payload json.RawMessage) error {
	if transport == "smtp" {
		blocked, err := s.blocksEmail(ctx, endpoint)
		if err != nil {
			return err
		}
		if blocked {
			return app.ErrNotificationEmailBlocked
		}
	}
	send := s.senders[transport]
	if send == nil {
		return fmt.Errorf("notification adapter %q: %w", transport, domain.ErrUnavailable)
	}
	return send(ctx, endpoint, key, keys, payload)
}
