package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/oauth2"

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
	senders map[string]pushSender // push senders by adapter
	mail    app.NotificationSender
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
	if channels["email"] && s.mail == nil {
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
		configured = configured || sender.over != nil && adapter != "matrix"
	}
	if !configured {
		return logging.Diagnostic("active notification push requires a configured sender")
	}
	return nil
}

// pushSend sends one registration a push: native and gateway senders read the decoded message, Web Push the stored
// payload as it is.
type pushSend func(ctx context.Context, endpoint, key string, keys json.RawMessage, message app.PushMessage, stored json.RawMessage) error

// pushSender is an adapter's send over its own client, which a resend replaces with a copy on a fresh connection.
type pushSender struct {
	client *http.Client
	over   func(*http.Client) pushSend
}

func loadNotificationTransports(ctx context.Context, store *postgres.Store, providers config.NotificationProviders, publicKey *string, matrix matrixclient.MatrixIDs, blocksEmail func(context.Context, string) (bool, error)) (notificationTransports, error) {
	public := push.PublicClient() // a person's own push gateway or Web Push endpoint
	gateway := push.MatrixGateway{Client: public, Matrix: matrix}
	s := notificationTransports{store: store, supportEmail: providers.SupportEmail, blocksEmail: blocksEmail, senders: map[string]pushSender{
		"webpush": {}, "apns": {}, "fcm": {},
		"matrix": {public, func(client *http.Client) pushSend { g := gateway; g.Client = client; return native(g.Send) }},
	}}
	if providers.SMTP.Address != "" {
		s.mail = smtp.Sender(providers.SMTP).Send
	}
	if publicKey != nil && providers.WebPush.Subject != "" && providers.WebPush.PrivateKey != "" {
		web := push.WebPush{Client: public, Subscriber: providers.WebPush.Subject, PublicKey: *publicKey, PrivateKey: providers.WebPush.PrivateKey}
		s.senders["webpush"] = pushSender{public, func(client *http.Client) pushSend {
			w := web
			w.Client = client
			return func(ctx context.Context, endpoint, key string, keys json.RawMessage, _ app.PushMessage, stored json.RawMessage) error {
				return w.Send(ctx, endpoint, key, keys, stored)
			}
		}}
	}
	tokens := map[string]oauth2.TokenSource{} // one signing token source per Apple key, which every app of that key shares
	apns := func(team, keyID string, key []byte, sender push.APNs) (pushSender, error) {
		credential := team + "\x00" + keyID + "\x00" + string(key)
		if tokens[credential] == nil {
			source, err := push.APNsTokens(team, keyID, key)
			if err != nil {
				return pushSender{}, err
			}
			tokens[credential] = source
		}
		sender.Tokens = tokens[credential]
		return pushSender{http.DefaultClient, func(client *http.Client) pushSend { a := sender; a.Client = client; return native(a.Send) }}, nil
	}
	var err error
	if a := providers.APNs; len(a.Key) > 0 {
		if s.senders["apns"], err = apns(a.Team, a.KeyID, a.Key, push.APNs{Endpoint: a.Endpoint, Topic: a.Topic}); err != nil {
			return s, err
		}
	}
	var fcm *push.FCM
	if f := providers.FCM; len(f.ServiceAccount) > 0 {
		source, err := push.FCMServiceAccount(ctx, f.ServiceAccount)
		if err != nil {
			return s, err
		}
		fcm = &push.FCM{Client: http.DefaultClient, Endpoint: "https://fcm.googleapis.com", Project: f.Project, Tokens: source}
		legacy := *fcm
		s.senders["fcm"] = pushSender{http.DefaultClient, func(client *http.Client) pushSend { f := legacy; f.Client = client; return native(f.Send) }}
	}
	if s.alkemio.types, err = pushTypes("the Alkemio app", providers.PushTypes, false, false); err != nil {
		return s, err
	}
	s.apps, err = loadPushApps(providers.Apps, fcm, apns, matrix)
	return s, err
}

// loadPushApps builds each configured app's sender: each APNs app on its own host and topic in its own form, whatever
// key it shares (#264), and every FCM app on the deployment's FCM provider.
func loadPushApps(apps map[string]config.PushApp, fcm *push.FCM, apns func(string, string, []byte, push.APNs) (pushSender, error), matrix matrixclient.MatrixIDs) (map[string]pushApp, error) {
	loaded := make(map[string]pushApp, len(apps))
	for id, configured := range apps {
		types, err := pushTypes("push_apps "+id, configured.PushTypes, configured.VoIP, configured.Transport == "fcm")
		switch {
		case err != nil:
			return nil, err
		case configured.Transport == "fcm" && fcm == nil:
			return nil, logging.Diagnostic("push_apps " + id + ": an FCM app needs FCM_PROJECT_ID and FCM_SERVICE_ACCOUNT_BASE64")
		case configured.Transport == "fcm":
			sender := *fcm
			sender.App, sender.Matrix = true, matrix
			loaded[id] = pushApp{send: pushSender{http.DefaultClient, func(client *http.Client) pushSend { f := sender; f.Client = client; return native(f.Send) }},
				fcm: true, types: types}
			continue
		}
		send, err := apns(configured.TeamID, configured.KeyID, configured.Key, push.APNs{Endpoint: configured.Endpoint, Topic: configured.Topic,
			App: true, VoIP: configured.VoIP, Matrix: matrix})
		if err != nil {
			return nil, fmt.Errorf("push_apps %s: %w", id, err)
		}
		loaded[id] = pushApp{send: send, voip: configured.VoIP, types: types}
	}
	return loaded, nil
}

// pushApp is a configured app's sender; calls reach a voip app or an FCM app, every other purpose any app but voip. An
// app with declared push types takes only those (#455).
type pushApp struct {
	send  pushSender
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

func (s notificationTransports) send(ctx context.Context, row app.NotificationDelivery) error {
	if row.Channel == "push" {
		return s.sendPush(ctx, row)
	}
	if resolve := kind.NotificationAttemptForKey(row.DestinationKey); resolve != nil {
		address, payload, err := resolve(ctx, row.OutboxID, s.origin, s.store)
		if err != nil {
			return err
		}
		return s.sendMail(ctx, address, row.ProviderKey(), payload)
	}
	if row.DestinationKey == kind.PlatformSupportDestination {
		return s.sendMail(ctx, s.supportEmail, row.ProviderKey(), row.Payload)
	}
	var target app.NotificationAddress
	_ = json.Unmarshal(row.Destination, &target)
	return s.sendMail(ctx, target.Address, row.ProviderKey(), row.Payload)
}

// pushAttempt and pushCalls are the user's limit of 2026-12-30 (S15 consent): "30 seconds per attempt, 3 resends, then
// give up."
const (
	pushAttempt = 30 * time.Second
	pushCalls   = 4
)

// endpointResult is one registration's send and its outcome.
type endpointResult struct {
	target app.NotificationPushTarget
	send   pushSender
	err    error
}

// sendPush sends the push to each of the recipient's registrations on its own, so a hung endpoint holds only its own
// send (the user: "(B) Send each push independently."). Any registration taking it is a sent push; when none did and an
// endpoint used up its calls, the push is given up for good.
func (s notificationTransports) sendPush(ctx context.Context, row app.NotificationDelivery) error {
	targets, err := s.store.NotificationPushTargets(ctx, *row.Recipient)
	if err != nil {
		return err
	}
	var message app.PushMessage
	_ = json.Unmarshal(row.Payload, &message)
	message.Purpose = row.Purpose
	sends, badge, counts := s.choose(targets, row.Purpose, message.Type())
	if err := s.completeMessage(ctx, &message, *row.Recipient, badge, counts); err != nil {
		return err
	}
	results := make(chan endpointResult, len(sends))
	for _, send := range sends {
		go sendTarget(ctx, send, row.ProviderKey(), message, row.Payload, results)
	}
	var failures error
	var feedback []app.NotificationPushFeedback
	delivered, givenUp := false, false
	for range sends {
		result := <-results
		gone, browser := errors.Is(result.err, app.ErrNotificationEndpointGone), result.target.Class == "browser"
		if gone || browser && result.err == nil {
			feedback = append(feedback, app.NotificationPushFeedback{ID: result.target.ID, TransportID: result.target.TransportID,
				Browser: browser, Gone: gone, Device: result.target.Device})
		} else {
			failures = errors.Join(failures, result.err)
		}
		delivered, givenUp = delivered || result.err == nil, givenUp || errors.Is(result.err, app.ErrNotificationGivenUp)
	}
	s.recordFeedback(ctx, *row.Recipient, feedback)
	switch {
	case delivered:
		return nil
	case givenUp:
		return errors.Join(app.ErrNotificationGivenUp, failures)
	case failures != nil:
		return failures
	}
	return app.ErrNotificationEndpointGone
}

// choose is the registrations that take the push, each with its sender, and whether any reads the badge (an Alkemio
// app on APNs, a messenger app other than VoIP, as its unread_count) or a pusher owner's counts. A logged-out device's
// registration is chosen whatever the push, to be retired unsent.
func (s notificationTransports) choose(targets []app.NotificationPushTarget, purpose, pushType string) ([]endpointResult, bool, bool) {
	covered := s.covered(targets, purpose, pushType)
	var sends []endpointResult
	badge, counts := false, false
	for _, target := range targets {
		configured, takes := s.takes(target, purpose, pushType, covered)
		if !takes && target.Live {
			continue
		}
		send := s.senders[target.Adapter]
		if target.App != nil && target.Class != "pusher" {
			send = configured.send
		}
		sends = append(sends, endpointResult{target: target, send: send})
		badge = badge || target.Live && target.Class == "native" && (target.App == nil && target.Adapter == "apns" || target.App != nil && !configured.voip)
		counts = counts || target.Live && target.Class == "pusher"
	}
	return sends, badge, counts
}

func (s notificationTransports) recordFeedback(ctx context.Context, recipient uuid.UUID, feedback []app.NotificationPushFeedback) {
	if len(feedback) == 0 {
		return
	}
	if err := s.store.RecordNotificationPush(ctx, recipient, feedback); err != nil {
		app.RequestLogger(ctx).Warn("push device update failed", zap.Stringer("recipientID", recipient), zap.Error(err))
	}
}

// completeMessage adds what the chosen registrations read at the send: the badge for an APNs or messenger alert, the
// owner's counts for a pusher's gateway.
func (s notificationTransports) completeMessage(ctx context.Context, message *app.PushMessage, recipient uuid.UUID, badge, counts bool) error {
	if counts {
		owner, err := s.store.MatrixPushCounts(ctx, recipient)
		if err != nil {
			return err
		}
		message.Counts = &owner
	}
	if badge {
		value, err := s.store.NotificationPushBadge(ctx, recipient)
		if err != nil {
			app.RequestLogger(ctx).Warn("iOS push badge lookup failed", zap.Stringer("recipientID", recipient), zap.Error(err))
			return nil
		}
		message.Badge = &value
	}
	return nil
}

// sendTarget sends one registration its push and reports the outcome, unless the registration belongs to a logged-out
// device, which is retired unsent.
func sendTarget(ctx context.Context, send endpointResult, key string, message app.PushMessage, stored json.RawMessage, results chan<- endpointResult) {
	switch {
	case !send.target.Live:
		send.err = app.ErrNotificationEndpointGone
	case send.send.over == nil: // kept: a configuration gap is no dead token
		send.err = fmt.Errorf("push %s %v: %w", send.target.Adapter, send.target.App, domain.ErrUnavailable)
	default:
		send.err = sendWithResends(ctx, send.send, send.target.Endpoint, key, send.target.Keys, message, stored)
	}
	results <- send
}

// sendWithResends gives each call its own 30 seconds and sends again, up to 3 times, a call whose outcome is unknown.
// Each resend goes over a fresh connection, a client copy whose transport is cloned and closed after, so a stuck pooled
// connection is never used again (the user: "it might be not push service, but network connection, temporary whatever").
// A ring that has stopped is not sent again: its sender checks the end before each call.
func sendWithResends(ctx context.Context, send pushSender, endpoint, key string, keys json.RawMessage, message app.PushMessage, stored json.RawMessage) error {
	client := send.client
	for call := 1; ; call++ {
		attempt, cancel := context.WithTimeout(ctx, pushAttempt)
		err := send.over(client)(attempt, endpoint, key, keys, message, stored)
		cancel()
		if client != send.client {
			client.CloseIdleConnections()
		}
		switch {
		case err == nil || errors.Is(err, app.ErrNotificationEndpointGone) || errors.Is(err, app.ErrNotificationRingEnded):
			return err
		case call == pushCalls: // the last resend failed, whatever the failure: a later claim would be a fifth call
			return fmt.Errorf("%w: %w", app.ErrNotificationGivenUp, err)
		case !errors.Is(err, app.ErrNotificationSendUnknown):
			return err
		}
		transport, _ := send.client.Transport.(*http.Transport)
		if transport == nil {
			transport = http.DefaultTransport.(*http.Transport)
		}
		fresh := *send.client
		fresh.Transport = transport.Clone()
		client = &fresh
	}
}

// native adapts a native or gateway sender, which reads the decoded message.
func native(send func(context.Context, string, string, json.RawMessage, app.PushMessage) error) pushSend {
	return func(ctx context.Context, endpoint, key string, keys json.RawMessage, message app.PushMessage, _ json.RawMessage) error {
		return send(ctx, endpoint, key, keys, message)
	}
}

func (s notificationTransports) sendMail(ctx context.Context, address, key string, payload json.RawMessage) error {
	blocked, err := s.blocksEmail(ctx, address)
	switch {
	case err != nil:
		return err
	case blocked:
		return app.ErrNotificationEmailBlocked
	case s.mail == nil:
		return fmt.Errorf("notification adapter %q: %w", "smtp", domain.ErrUnavailable)
	}
	return s.mail(ctx, address, key, nil, payload)
}

// covered is the platforms where a live registration of a configured app, or of the Alkemio app, takes the push by its
// own list and has a sender to take it with (#455).
func (s notificationTransports) covered(targets []app.NotificationPushTarget, purpose, pushType string) map[string]bool {
	covered := map[string]bool{}
	for _, target := range targets {
		configured, takes := s.takes(target, purpose, pushType, nil)
		sends := configured.send.over != nil || target.App == nil && s.senders[target.Adapter].over != nil
		covered[target.Adapter] = covered[target.Adapter] || takes && target.Live && sends
	}
	return covered
}

// takes is whether a registration takes a push of the purpose and type, and its configured app. A Matrix pusher takes
// the per-event Matrix push only, which nothing else takes (#375). iOS ends an app whose VoIP push reports no call, and
// only a configured app knows what a call push is. A phone app with declared push types takes only those, unless the
// push is a message or activity that no live registration on its platform takes by its list (covered, nil for none):
// then it falls back to the platform's other apps, so signing out of one app hands its pushes to the other
// (messaging-app, 2026-12-29, #455). A call never falls back.
func (s notificationTransports) takes(target app.NotificationPushTarget, purpose, pushType string, covered map[string]bool) (pushApp, bool) {
	pusher := target.Class == "pusher"
	if pusher != (purpose == kind.ChatPusherPurpose) {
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
