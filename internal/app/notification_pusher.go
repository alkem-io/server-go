package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// MatrixPusher is a stock Matrix client's HTTP pusher (Matrix client-server API, POST /_matrix/client/v3/pushers/set):
// each event its owner's push rules notify of goes to its push gateway as event_id_only (#375, seed decision
// 2026-12-29). Core keeps it as a push registration of the pusher class, bound to the device that set it, so the
// device's logout ends it (#270).
type MatrixPusher struct {
	AppID             string         `json:"app_id"`
	PushKey           string         `json:"pushkey"`
	Kind              string         `json:"kind"`
	AppDisplayName    string         `json:"app_display_name"`
	DeviceDisplayName string         `json:"device_display_name"`
	ProfileTag        string         `json:"profile_tag,omitempty"`
	Lang              string         `json:"lang"`
	Data              map[string]any `json:"data"`
}

// The Matrix push gateway path a pusher's data.url names, and the one format Core sends.
const (
	MatrixPushGatewayPath = "/_matrix/push/v1/notify"
	MatrixPushEventIDOnly = "event_id_only"
	matrixPusherTransport = "matrix"
)

// MatrixPusherRequest is a POST /pushers/set body: Kind nil deletes the pusher, Append keeps other people's pushers of
// the same app id and pushkey.
type MatrixPusherRequest struct {
	MatrixPusher
	Kind   *string
	Append bool
}

// MatrixPusherEndpoint is the registration endpoint of a person's pusher: one registration per person, app id and
// pushkey, the key a Matrix homeserver keeps pushers by.
func MatrixPusherEndpoint(actor uuid.UUID, pusherApp, pushKey string) string {
	return "matrix:" + uuid.NewSHA1(actor, fmt.Appendf(nil, "%d:%s%s", len(pusherApp), pusherApp, pushKey)).String()
}

func (s *NotificationService) MatrixPushers(ctx context.Context) ([]MatrixPusher, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Authentication.Device == nil {
		return nil, domain.ErrForbidden
	}
	return s.Repo.ListMatrixPushers(ctx, actor.Effective)
}

// SetMatrixPusher creates, replaces or deletes the caller's pusher. Only a device-bound caller sets one, so its device's
// logout ends it; any of the caller's sessions deletes one.
func (s *NotificationService) SetMatrixPusher(ctx context.Context, request MatrixPusherRequest) error {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Authentication.Device == nil {
		return domain.ErrForbidden
	}
	if err := validMatrixPusher(request); err != nil {
		return err
	}
	endpoint := MatrixPusherEndpoint(actor.Effective, request.AppID, request.PushKey)
	return s.Repo.WithNotificationWrite(ctx, func(ctx context.Context, tx NotificationWriteTx) error {
		if request.Kind == nil {
			return tx.DeleteMatrixPusher(ctx, actor.Effective, endpoint)
		}
		transport, err := tx.FindPushTransport(ctx, matrixPusherTransport)
		if err != nil {
			return err
		}
		input := PushRegistration{Transport: matrixPusherTransport, Endpoint: endpoint, App: &request.AppID}
		if err := bindDevice(ctx, tx, actor, &input); err != nil {
			return err
		}
		request.MatrixPusher.Kind = *request.Kind
		if input.Keys, err = json.Marshal(request.MatrixPusher); err != nil {
			return err
		}
		if _, err := tx.BindPush(ctx, actor.Effective, input, transport); err != nil {
			return err
		}
		if request.Append {
			return nil
		}
		return tx.DeleteOtherMatrixPushers(ctx, actor.Effective, request.AppID, request.PushKey)
	})
}

// validMatrixPusher checks a request as the Matrix client-server API states it: app_id at most 64 characters and
// pushkey at most 512 bytes, both always; an http pusher's display names, language and data, whose url is an HTTPS
// push gateway notify URL. Core sends only event_id_only and has no e-mail pusher.
func validMatrixPusher(request MatrixPusherRequest) error {
	switch {
	case request.AppID == "" || utf8.RuneCountInString(request.AppID) > 64 || request.PushKey == "" || len(request.PushKey) > 512:
		return fmt.Errorf("app_id and pushkey: %w", domain.ErrInvalid)
	case request.Kind == nil:
		return nil
	case *request.Kind != "http":
		return fmt.Errorf("kind %q: %w", *request.Kind, domain.ErrInvalid)
	case request.AppDisplayName == "" || request.DeviceDisplayName == "" || request.Lang == "" || request.Data == nil:
		return fmt.Errorf("app_display_name, device_display_name, lang and data: %w", domain.ErrInvalid)
	}
	return validMatrixPusherData(request.Data)
}

func validMatrixPusherData(data map[string]any) error {
	gateway, _ := data["url"].(string)
	parsed, err := url.Parse(gateway)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Path != MatrixPushGatewayPath {
		return fmt.Errorf("data.url must be an HTTPS URL with the path %s: %w", MatrixPushGatewayPath, domain.ErrInvalid)
	}
	if data["format"] != MatrixPushEventIDOnly {
		return fmt.Errorf("data.format must be %s: %w", MatrixPushEventIDOnly, domain.ErrInvalid)
	}
	return nil
}

// MatrixPushCounts are a push gateway notification's counts (Matrix push gateway API): the owner's rooms with unread
// notifications and their unread rings and call invites.
type MatrixPushCounts struct {
	Unread      int64 `json:"unread"`
	MissedCalls int64 `json:"missed_calls"`
}
