package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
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
	tokens := map[string]*push.Tokens{} // one signing token source per Apple key, which every app of that key shares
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
// give up." Each endpoint of a push has pushCalls calls in all, whatever the claims that make them.
const (
	pushAttempt = 30 * time.Second
	pushCalls   = 4
)

// settlement is where one registration's calls ended.
type settlement struct {
	progress app.PushEndpointProgress
	err      error // the last call's failure while the endpoint has calls left
}

// sendPush sends the push to each of the recipient's registrations on its own, so a hung endpoint holds only its own
// send (the user: "(B) Send each push independently."). Each endpoint's calls are kept in the claimed row as they are
// made, so a later claim resumes them. An endpoint with calls left after a failure is tried again on a later claim; once
// none is left, any registration taking it makes a sent push; otherwise the push is given up, as unknown when a call's
// answer was never known. What earlier claims saved counts too, a registration removed since and a failed read included.
func (s notificationTransports) sendPush(ctx context.Context, row app.NotificationDelivery) error {
	var stored map[uuid.UUID]app.PushEndpointProgress
	_ = json.Unmarshal(row.Destination, &stored)
	settled := make([]settlement, 0, len(stored)+1)
	for _, previous := range stored { // a call reserved but never answered is unknown
		previous.Unknown = previous.Unknown || previous.Answered < previous.Calls
		settled = append(settled, settlement{progress: previous})
	}
	targets, err := s.store.NotificationPushTargets(ctx, *row.Recipient)
	if err != nil {
		return pushOutcome(append(settled, settlement{err: err}))
	}
	var message app.PushMessage
	_ = json.Unmarshal(row.Payload, &message)
	message.Purpose = cmp.Or(message.Purpose, row.Purpose) // a chat event a mention rule decided is labelled a mention
	sends, badge, counts := s.choose(targets, row.Purpose, message.Type())
	if err := s.completeMessage(ctx, &message, *row.Recipient, badge, counts); err != nil {
		return pushOutcome(append(settled, settlement{err: err}))
	}
	results := make(chan settlement, len(sends))
	for _, send := range sends {
		previous, found := stored[send.target.Binding]
		go s.sendTarget(ctx, row, send, previous, found, message, results)
	}
	for range sends {
		settled = append(settled, <-results)
	}
	return pushOutcome(settled)
}

// pushOutcome is the delivery's result from where its endpoints' calls ended.
func pushOutcome(settled []settlement) error {
	var failures, retried error
	delivered, exhausted, unknown, ended := false, false, false, false
	for _, result := range settled {
		failures = errors.Join(failures, result.err)
		if !errors.Is(result.err, domain.ErrUnavailable) { // a configuration gap outlasts any claim
			retried = errors.Join(retried, result.err)
		}
		outcome := result.progress.Outcome
		delivered, ended = delivered || outcome == "accepted", ended || outcome == "ended"
		exhausted = exhausted || outcome == "" && result.progress.Calls >= pushCalls
		unknown = unknown || result.progress.Unknown
	}
	if delivered && retried != nil { // tried again, whatever its siblings did; on the last claim the acceptance makes it sent
		return errors.Join(retried, app.ErrNotificationPushDelivered)
	}
	if delivered {
		return nil
	}
	return pushUndelivered(failures, unknown, exhausted, ended)
}

// pushUndelivered is the result of a push no endpoint took: a failure with calls left is tried again on a later claim.
func pushUndelivered(failures error, unknown, exhausted, ended bool) error {
	switch {
	case failures != nil && unknown: // on the last claim, the unknown call outlives the failure
		return errors.Join(failures, app.ErrNotificationPushUncertain)
	case failures != nil:
		return failures
	case unknown: // an earlier unknown call outlives a later end of the ring
		return app.ErrNotificationPushUnknown
	case exhausted:
		return app.ErrNotificationGivenUp
	case ended:
		return app.ErrNotificationRingEnded
	}
	return app.ErrNotificationEndpointGone
}

// sendTarget makes the registration's remaining calls. A logged-out device's registration is retired unsent.
func (s notificationTransports) sendTarget(ctx context.Context, row app.NotificationDelivery, send pushRoute, previous app.PushEndpointProgress, found bool,
	message app.PushMessage, results chan<- settlement) {
	progress := previous
	progress.Unknown = progress.Unknown || progress.Answered < progress.Calls // a reserved call never answered
	progress.Answered = progress.Calls
	write := func(next app.PushEndpointProgress) error { // from the value last written: a stale claim writes nothing
		var last *app.PushEndpointProgress
		if found {
			last = &previous
		}
		ok, err := s.store.UpdatePushEndpointProgress(ctx, row, send.target.Binding, last, next)
		if err == nil && !ok {
			err = fmt.Errorf("push %s: the claim moved on: %w", send.target.ID, domain.ErrConflict)
		}
		previous, found = next, true
		return err
	}
	var err error
	switch {
	case progress.Outcome != "" || progress.Calls >= pushCalls: // ended on an earlier claim
	case !send.target.Live:
		progress.Outcome = "retired"
		s.recordFeedback(ctx, *row.Recipient, send.target, progress.Outcome)
	case send.send.over == nil: // kept: a configuration gap is no dead token
		err = fmt.Errorf("push %s %v: %w", send.target.Adapter, send.target.App, domain.ErrUnavailable)
	default:
		progress, err = s.callTarget(ctx, row, send, progress, message, write)
	}
	results <- settlement{progress, err}
}

// callTarget makes the calls, each reserved in the row before it is made and its answer kept after, each with its own
// 30 seconds and over a fresh connection after the first, so a stuck pooled connection is never used again (the user:
// "it might be not push service, but network connection, temporary whatever"). An unknown outcome is sent again while
// a call is left; another failure leaves the rest to a later claim. A ring that has stopped is not sent again: its
// sender checks the end before each call.
func (s notificationTransports) callTarget(ctx context.Context, row app.NotificationDelivery, send pushRoute, progress app.PushEndpointProgress,
	message app.PushMessage, write func(app.PushEndpointProgress) error) (app.PushEndpointProgress, error) {
	client := send.send.client
	for progress.Calls < pushCalls {
		progress.Calls++
		if err := write(progress); err != nil {
			return progress, err
		}
		attempt, cancel := context.WithTimeout(ctx, pushAttempt)
		err := send.send.over(client)(attempt, send.target.Endpoint, row.ProviderKey(), send.target.Keys, message, row.Payload)
		cancel()
		if client != send.send.client {
			client.CloseIdleConnections()
		}
		unknown := errors.Is(err, app.ErrNotificationSendUnknown)
		progress.Answered, progress.Unknown = progress.Calls, progress.Unknown || unknown
		switch {
		case err == nil:
			progress.Outcome = "accepted"
		case errors.Is(err, app.ErrNotificationEndpointGone):
			progress.Outcome = "retired"
		case errors.Is(err, app.ErrNotificationRingEnded):
			progress.Outcome = "ended"
		}
		if werr := write(progress); werr != nil {
			return progress, werr
		}
		s.recordFeedback(ctx, *row.Recipient, send.target, progress.Outcome)
		switch {
		case progress.Outcome != "":
			return progress, nil
		case !unknown && progress.Calls < pushCalls:
			return progress, err
		case !unknown:
			return progress, nil // the last call failed: the endpoint's calls are used up
		}
		transport, _ := send.send.client.Transport.(*http.Transport)
		if transport == nil {
			transport = http.DefaultTransport.(*http.Transport)
		}
		fresh := *send.send.client
		fresh.Transport = transport.Clone()
		client = &fresh
	}
	return progress, nil
}

// choose is the registrations that take the push, each with its sender, and whether any reads the badge (an Alkemio
// app on APNs, a messenger app other than VoIP, as its unread_count) or a pusher owner's counts. Each registration's
// route is resolved once; a phone app with declared push types takes only those, unless the push is a message or
// activity that no live registration on its platform takes by its list: then it falls back to the platform's other
// apps, so signing out of one app hands its pushes to the other (messaging-app, 2026-12-29, #455). A call never falls
// back. A logged-out device's registration is chosen whatever the push, to be retired unsent.
func (s notificationTransports) choose(targets []app.NotificationPushTarget, purpose, pushType string) ([]pushRoute, bool, bool) {
	routes := make([]pushRoute, len(targets))
	covered := map[string]bool{}
	for i, target := range targets {
		routes[i] = s.route(target, purpose, pushType)
		covered[target.Adapter] = covered[target.Adapter] || routes[i].covers
	}
	var sends []pushRoute
	badge, counts := false, false
	for _, route := range routes {
		target := route.target
		takes := route.fits && (route.listed || pushType != app.PushTypeCall && !covered[target.Adapter])
		if !takes && target.Live {
			continue
		}
		sends = append(sends, route)
		badge, counts = badge || route.badge(), counts || target.Live && target.Class == "pusher"
	}
	return sends, badge, counts
}

// pushRoute is one registration's configured app and sender, whether its kind takes the purpose, and whether its app
// takes the push's type by its own list (#455).
type pushRoute struct {
	target       app.NotificationPushTarget
	app          pushApp
	send         pushSender
	fits, listed bool
	covers       bool // live and able to send, it takes the push by its own list: its platform needs no fallback
}

// badge is whether the live registration shows the badge: an Alkemio app on APNs, or a configured app other than VoIP.
func (r pushRoute) badge() bool {
	return r.target.Live && r.target.Class == "native" && (r.target.App == nil && r.target.Adapter == "apns" || r.target.App != nil && !r.app.voip)
}

// route resolves a registration once. A Matrix pusher takes a chat event, a ring and a receipt's counts, and nothing else
// (#375). iOS ends an app whose VoIP push reports no call, and only a configured app knows what a call push is.
func (s notificationTransports) route(target app.NotificationPushTarget, purpose, pushType string) pushRoute {
	pusher := target.Class == "pusher"
	r := pushRoute{target: target, send: s.senders[target.Adapter]}
	switch {
	case target.App != nil && !pusher: // a pusher's app is its Matrix app id
		r.app = s.apps[*target.App]
		r.send = r.app.send
	case target.Class == "native":
		r.app = s.alkemio
	}
	r.listed = r.app.types == nil || r.app.types[pushType]
	switch purpose {
	case kind.ChatCallPurpose: // one ring decision rings a call-capable app and a Matrix pusher
		r.fits = pusher || r.app.voip || r.app.fcm
	case kind.ChatPusherPurpose: // a chat event reaches every class; a receipt's counts, no message, only pushers
		r.fits = pusher || pushType == app.PushTypeMessage && !r.app.voip
	default:
		r.fits = !pusher && !r.app.voip
	}
	r.covers = r.fits && r.listed && target.Live && r.send.over != nil
	return r
}

// recordFeedback retires a gone registration, or notes a browser registration's accepted push, as the send read it.
func (s notificationTransports) recordFeedback(ctx context.Context, recipient uuid.UUID, target app.NotificationPushTarget, outcome string) {
	browser, gone := target.Class == "browser", outcome == "retired"
	if !gone && (!browser || outcome != "accepted") {
		return
	}
	feedback := app.NotificationPushFeedback{ID: target.ID, Binding: target.Binding, Browser: browser, Gone: gone}
	if err := s.store.RecordNotificationPush(ctx, feedback); err != nil {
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
