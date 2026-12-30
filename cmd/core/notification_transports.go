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
	alkemio pushApp            // the Alkemio app, a native registration without an app id: its push types (#455)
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
	public := push.PublicClient() // a person's own push gateway or Web Push endpoint
	s := notificationTransports{store: store, supportEmail: providers.SupportEmail, blocksEmail: blocksEmail, senders: map[string]app.NotificationSender{
		"smtp": nil, "webpush": nil, "apns": nil, "fcm": nil,
		"matrix": push.MatrixGateway{Client: public, Matrix: matrix}.Send,
	}}
	if providers.SMTP.Address != "" {
		s.senders["smtp"] = smtp.Sender(providers.SMTP).Send
	}
	if publicKey != nil && providers.WebPush.Subject != "" && providers.WebPush.PrivateKey != "" {
		s.senders["webpush"] = (push.WebPush{Client: public, Subscriber: providers.WebPush.Subject,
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

// pushApp is a configured app's sender; calls reach a voip app or an FCM app, every other purpose any app but voip. An
// app with declared push types takes only those (#455).
type pushApp struct {
	send  app.NotificationSender
	voip  bool
	fcm   bool
	types map[string]bool
}

// pushTypes is an app's declared push types (push_types, #455), nil without a list. A type the app cannot take fails
// startup: a call needs a call-capable app, and a voip app takes calls only.
func pushTypes(owner string, listed []string, voip, fcm bool) (map[string]bool, error) {
	if listed == nil {
		return nil, nil
	}
	takes := map[string]bool{app.PushTypeMessage: !voip, app.PushTypeActivity: !voip, app.PushTypeCall: voip || fcm}
	types := make(map[string]bool, len(listed))
	for _, name := range listed {
		if !takes[name] {
			return nil, logging.Diagnostic(owner + ": push_types cannot name " + name + " (message, activity, call; a call only for a voip or FCM app, a voip app calls only)")
		}
		types[name] = true
	}
	return types, nil
}

func (s *notificationTransports) loadPushApps(ctx context.Context, providers config.NotificationProviders, matrix matrixclient.MatrixIDs) error {
	var err error
	if s.alkemio.types, err = pushTypes("the Alkemio app", providers.PushTypes, false, false); err != nil {
		return err
	}
	s.apps = make(map[string]pushApp, len(providers.Apps))
	for id, configured := range providers.Apps {
		types, err := pushTypes("push_apps "+id, configured.PushTypes, configured.VoIP, configured.Transport == "fcm")
		if err != nil {
			return err
		}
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
			s.apps[id] = pushApp{send: sender.Send, fcm: true, types: types}
			continue
		}
		sender, err := push.NewAPNs(http.DefaultClient, configured.Endpoint, configured.Topic, configured.TeamID, configured.KeyID, configured.Key)
		if err != nil {
			return fmt.Errorf("push_apps %s: %w", id, err)
		}
		sender.App, sender.VoIP, sender.Matrix = true, configured.VoIP, matrix
		s.apps[id] = pushApp{send: sender.Send, voip: configured.VoIP, types: types}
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
	key, pushType := row.ProviderKey(), message.Type()
	covered := s.covered(targets, row.Purpose, pushType)
	for _, target := range targets {
		configured, takes := s.takes(target, row.Purpose, pushType, covered)
		if !takes && target.Live { // a logged-out device's registration is retired whatever the purpose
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
// APNs registration or a messenger app the badge (its unread_count).
func (s notificationTransports) pushMessage(ctx context.Context, row app.NotificationDelivery, targets []app.NotificationPushTarget) (app.PushMessage, error) {
	var message app.PushMessage
	_ = json.Unmarshal(row.Payload, &message)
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

// covered is the platforms where a live registration of a configured app, or of the Alkemio app, takes the push by its
// own list and has a sender to take it with (#455).
func (s notificationTransports) covered(targets []app.NotificationPushTarget, purpose, pushType string) map[string]bool {
	covered := map[string]bool{}
	for _, target := range targets {
		configured, takes := s.takes(target, purpose, pushType, nil)
		sends := configured.send != nil || target.App == nil && s.senders[target.Adapter] != nil
		covered[target.Adapter] = covered[target.Adapter] || takes && target.Live && sends
	}
	return covered
}

// takes is whether a registration takes a push of the purpose and type, and its configured app. A Matrix pusher takes
// the per-event Matrix push only, which nothing else takes (#375). A browser takes no activity push: the activity stream
// is pushed to phones and tablets only (the user, 2026-12-30). iOS ends an app whose VoIP push reports no call, and
// only a configured app knows what a call push is. A phone app with declared push types takes only those, unless the
// push is a message or activity that no live registration on its platform takes by its list (covered, nil for none):
// then it falls back to the platform's other apps, so signing out of one app hands its pushes to the other
// (messaging-app, 2026-12-29, #455). A call never falls back.
func (s notificationTransports) takes(target app.NotificationPushTarget, purpose, pushType string, covered map[string]bool) (pushApp, bool) {
	pusher := target.Class == "pusher"
	if pusher != (purpose == kind.ChatMatrixEventPurpose) || target.Class == "browser" && pushType == app.PushTypeActivity {
		return pushApp{}, false
	}
	var configured pushApp
	switch {
	case target.App != nil && !pusher: // a pusher's app is its Matrix app id
		configured = s.apps[*target.App]
	case target.Class == "native":
		configured = s.alkemio
	}
	if configured.types != nil && !configured.types[pushType] && (covered == nil || covered[target.Adapter] || pushType == app.PushTypeCall) {
		return configured, false
	}
	if purpose == kind.ChatCallPurpose {
		return configured, configured.voip || configured.fcm
	}
	return configured, !configured.voip
}

// sendTarget sends one registration its form of the message: a Matrix pusher the event push with counts, a configured app the
// full message, any other registration today's payload plus the iOS badge.
func (s notificationTransports) sendTarget(ctx context.Context, target app.NotificationPushTarget, configured pushApp, key string, message app.PushMessage, stored json.RawMessage) error {
	switch {
	case !target.Live:
		return app.ErrNotificationEndpointGone // a registration of a logged-out device is retired unsent
	case message.Expires != nil && time.Now().UnixMilli() >= *message.Expires:
		return app.ErrNotificationRingEnded // a ring that has stopped: a device online now would still show it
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
