package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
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
	apps    map[string]pushApp // configured push apps by id (push_apps, #264)
	origin  string

	supportEmail string
	blocksEmail  func(context.Context, string) (bool, error)
}

func notificationDeliveryWorker(ctx context.Context, store *postgres.Store, bindings []kind.Binding, providers config.NotificationProviders, publicKey *string, origin string, matrix matrixclient.MatrixIDs, blocksEmail func(context.Context, string) (bool, error)) (*app.NotificationDeliveryWorker, error) {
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
	transports, err := loadNotificationTransports(ctx, store, providers, publicKey, matrix, blocksEmail)
	if err != nil {
		return nil, err
	}
	if err := transports.validate(ctx, channels); err != nil {
		return nil, err
	}
	transports.origin = strings.TrimRight(origin, "/")
	return &app.NotificationDeliveryWorker{Store: store, Send: transports.send, Origin: transports.origin, Poll: outboxPollInterval}, nil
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
	configured := len(s.apps) > 0 // a configured push app is a sender of its own
	for _, adapter := range adapters {
		sender, known := s.senders[adapter]
		if !known {
			return fmt.Errorf("notification push adapter %q: %w", adapter, domain.ErrKindUnbound)
		}
		// The Matrix gateway needs no configuration, so it shows no push provider configured.
		configured = configured || sender != nil && adapter != "matrix"
	}
	if !configured {
		return logging.Diagnostic("active notification push requires a configured sender")
	}
	return nil
}

func loadNotificationTransports(ctx context.Context, store *postgres.Store, providers config.NotificationProviders, publicKey *string, matrix matrixclient.MatrixIDs, blocksEmail func(context.Context, string) (bool, error)) (notificationTransports, error) {
	s := notificationTransports{store: store, supportEmail: providers.SupportEmail, blocksEmail: blocksEmail, senders: map[string]app.NotificationSender{
		"smtp": nil, "webpush": nil, "apns": nil, "fcm": nil,
		"matrix": push.MatrixGateway{Client: http.DefaultClient, Matrix: matrix}.Send,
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
	return s, s.loadPushApps(ctx, providers, matrix)
}

// pushApp is a configured app's sender; calls reach a voip app or an FCM app, every other purpose any app but voip.
type pushApp struct {
	send app.NotificationSender
	voip bool
	fcm  bool
}

func (s *notificationTransports) loadPushApps(ctx context.Context, providers config.NotificationProviders, matrix matrixclient.MatrixIDs) error {
	s.apps = make(map[string]pushApp, len(providers.Apps))
	for id, configured := range providers.Apps {
		if configured.Transport == "fcm" {
			f := providers.FCM
			if len(f.ServiceAccount) == 0 {
				return logging.Diagnostic("push_apps " + id + ": an FCM app needs FCM_PROJECT_ID and FCM_SERVICE_ACCOUNT_BASE64")
			}
			tokens, err := push.FCMServiceAccount(ctx, f.ServiceAccount)
			if err != nil {
				return err
			}
			sender := push.FCM{Client: http.DefaultClient, Endpoint: "https://fcm.googleapis.com", Project: f.Project, Tokens: tokens, App: true, Matrix: matrix}
			s.apps[id] = pushApp{send: sender.Send, fcm: true}
			continue
		}
		sender, err := push.NewAPNs(http.DefaultClient, configured.Endpoint, configured.Topic, configured.TeamID, configured.KeyID, configured.Key)
		if err != nil {
			return fmt.Errorf("push_apps %s: %w", id, err)
		}
		sender.App, sender.VoIP, sender.Matrix = true, configured.VoIP, matrix
		s.apps[id] = pushApp{send: sender.Send, voip: configured.VoIP}
	}
	return nil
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
	message, err := s.pushMessage(ctx, row, targets)
	if err != nil {
		return err
	}
	var failures error
	var feedback []app.NotificationPushFeedback
	delivered := false
	key := row.ProviderKey()
	platforms := s.handsets(targets)
	for _, target := range targets {
		configured, takes := s.takes(target, row.Purpose)
		if target.Live && (!takes || platforms.superseded(target, message)) { // a logged-out device's registration is retired whatever the purpose
			continue
		}
		err := s.sendTarget(ctx, target, configured, key, message, row.Payload)
		gone := errors.Is(err, app.ErrNotificationEndpointGone)
		browser := target.Class == "browser"
		if gone || (browser && err == nil) {
			feedback = append(feedback, app.NotificationPushFeedback{ID: target.ID, TransportID: target.TransportID, Browser: browser, Gone: gone,
				Device: target.Device})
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

// pushMessage is the delivery's message with what it carries at the send: a pusher's gateway its owner's counts, an
// APNs registration or a messenger app the badge (its unread_count). A ring that has stopped ringing is sent to no one,
// as a device online now would still show it.
func (s notificationTransports) pushMessage(ctx context.Context, row app.NotificationDelivery, targets []app.NotificationPushTarget) (app.PushMessage, error) {
	var message app.PushMessage
	_ = json.Unmarshal(row.Payload, &message)
	if message.Expires != nil && time.Now().UnixMilli() >= *message.Expires {
		return message, app.ErrNotificationRingEnded
	}
	message.Purpose = row.Purpose
	if row.Purpose == kind.ChatMatrixEventPurpose {
		counts, err := s.store.MatrixPushCounts(ctx, *row.Recipient)
		if err != nil {
			return message, err
		}
		message.Counts = &counts
	}
	if slices.ContainsFunc(targets, func(target app.NotificationPushTarget) bool { return target.Adapter == "apns" || target.App != nil }) {
		badge, err := s.store.NotificationPushBadge(ctx, *row.Recipient)
		if err != nil {
			app.RequestLogger(ctx).Warn("iOS push badge lookup failed", zap.Stringer("recipientID", *row.Recipient), zap.Error(err))
		} else {
			message.Badge = &badge
		}
	}
	return message, nil
}

// takes is whether a registration takes a push of the purpose, and its configured app. A Matrix pusher takes the
// per-event Matrix push only, which nothing else takes (#375). iOS ends an app whose VoIP push reports no call, and only
// a configured app knows what a call push is.
func (s notificationTransports) takes(target app.NotificationPushTarget, purpose string) (pushApp, bool) {
	pusher := target.Class == "pusher"
	if pusher != (purpose == kind.ChatMatrixEventPurpose) {
		return pushApp{}, false
	}
	var configured pushApp
	if target.App != nil && !pusher { // a pusher's app is its Matrix app id
		configured = s.apps[*target.App]
	}
	if purpose == kind.ChatCallPurpose {
		return configured, configured.voip || configured.fcm
	}
	return configured, !configured.voip
}

// handsets is which of the two mobile apps a person has live registrations of on each push platform (APNs, FCM): the
// messenger (a configured app that is not VoIP) and the Alkemio app (no app).
type handsets map[string]struct{ messenger, alkemio bool }

func (s notificationTransports) handsets(targets []app.NotificationPushTarget) handsets {
	platforms := handsets{}
	for _, target := range targets {
		if !target.Live {
			continue
		}
		apps := platforms[target.Adapter]
		if target.App == nil {
			apps.alkemio = true
		} else if configured, known := s.apps[*target.App]; known && !configured.voip {
			apps.messenger = true
		}
		platforms[target.Adapter] = apps
	}
	return platforms
}

// superseded is whether the person's other app on the registration's platform takes the push instead, so one app shows
// it (the user, through messaging-app, 2026-12-29): a push about a room (a message, a mention, a ring) goes to the
// messenger alone where it is registered, any other push to the Alkemio app alone. Each falls back to the other app once
// that one's registration ends (signed out, uninstalled). The server cannot tell two apps share a handset, so the
// platform stands in for it; Web Push and Matrix pushers have no counterpart and are never superseded.
func (h handsets) superseded(target app.NotificationPushTarget, message app.PushMessage) bool {
	apps := h[target.Adapter]
	if target.App == nil {
		return message.Room != nil && apps.messenger
	}
	return message.Room == nil && apps.alkemio
}

// sendTarget sends one registration its form of the message: a Matrix pusher the event push with counts, a configured app the
// full message, any other registration today's payload plus the iOS badge.
func (s notificationTransports) sendTarget(ctx context.Context, target app.NotificationPushTarget, configured pushApp, key string, message app.PushMessage, stored json.RawMessage) error {
	switch {
	case !target.Live:
		return app.ErrNotificationEndpointGone // a registration of a logged-out device is retired unsent
	case target.Class == "pusher":
		payload, _ := json.Marshal(message)
		return s.sendTo(ctx, target.Adapter, target.Endpoint, key, target.Keys, payload)
	case target.App != nil && configured.send == nil:
		return fmt.Errorf("push app %q: %w", *target.App, domain.ErrUnavailable) // kept: a configuration gap is no dead token
	case configured.send != nil:
		payload, _ := json.Marshal(message)
		return configured.send(ctx, target.Endpoint, key, target.Keys, payload)
	}
	payload := stored
	if target.Adapter == "apns" && message.Badge != nil {
		legacy := app.PushMessage{Title: message.Title, Body: message.Body, URL: message.URL, Tag: message.Tag, Badge: message.Badge}
		payload, _ = json.Marshal(legacy)
	}
	return s.sendTo(ctx, target.Adapter, target.Endpoint, key, target.Keys, payload)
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
