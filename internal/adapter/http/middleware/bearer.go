package middleware

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type BearerIdentity struct {
	ClientID        app.OAuthClientID
	VerifiedEmail   string
	ActorID         uuid.UUID
	KratosID        uuid.UUID
	IssuedAt        *time.Time
	AuthenticatedAt *time.Time
	AAL2            bool
	Device          *app.MatrixDevice
}

// HydraBearer validates RS256 Hydra access/id tokens for the M2M path
// signature via the injected KeySet (RemoteKeySet
// in production wiring, StaticKeySet in tests), issuer + expiry via go-oidc,
// then the aud allow-list and the required alkemio_actor_id claim.
type HydraBearer struct {
	issuer   string
	keys     oidc.KeySet
	audAllow map[string]bool
}

func NewHydraBearer(issuer string, keySet oidc.KeySet, audAllowList []string) *HydraBearer {
	allow := make(map[string]bool, len(audAllowList))
	for _, a := range audAllowList {
		allow[a] = true
	}
	return &HydraBearer{
		issuer:   issuer,
		keys:     keySet,
		audAllow: allow,
	}
}

type bearerKeyCall struct {
	oidc.KeySet
	err error
}

func (k *bearerKeyCall) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	payload, err := k.KeySet.VerifySignature(ctx, raw)
	k.err = err
	return payload, err
}

func (b *HydraBearer) Verify(ctx context.Context, raw string) (BearerIdentity, error) {
	keys := &bearerKeyCall{KeySet: b.keys}
	tok, err := oidc.NewVerifier(b.issuer, keys, &oidc.Config{SkipClientIDCheck: true}).Verify(ctx, raw)
	if err != nil {
		// The pinned RemoteKeySet wraps retrieval failures; signature refusals
		// have no cause. IDTokenVerifier flattens both, so retain the per-call cause.
		if _, remote := b.keys.(*oidc.RemoteKeySet); remote && errors.Unwrap(keys.err) != nil {
			return BearerIdentity{}, fmt.Errorf("bearer key retrieval: %w: %w", domain.ErrUnavailable, keys.err)
		}
		return BearerIdentity{}, fmt.Errorf("bearer verify: %w", err)
	}
	allowed := false
	for _, aud := range tok.Audience {
		if b.audAllow[aud] {
			allowed = true
			break
		}
	}
	if !allowed {
		return BearerIdentity{}, fmt.Errorf("bearer aud %v not in allow-list", tok.Audience)
	}
	var claims struct {
		ClientID        app.OAuthClientID `json:"client_id"`
		ActorID         uuid.UUID         `json:"alkemio_actor_id"`
		Email           string            `json:"email"`
		EmailVerified   bool              `json:"email_verified"`
		AuthenticatedAt int64             `json:"alkemio_authenticated_at"`
		Scopes          []string          `json:"scp"`
		Extra           struct {
			AuthenticatedAt  int64     `json:"alkemio_authenticated_at"`
			ACR              string    `json:"acr"`
			ConsentRequestID uuid.UUID `json:"consent_request_id"`
		} `json:"ext"`
	}
	if err := tok.Claims(&claims); err != nil {
		return BearerIdentity{}, fmt.Errorf("bearer claims: %w", err)
	}
	if claims.ActorID == uuid.Nil {
		return BearerIdentity{}, errors.New("bearer missing alkemio_actor_id claim")
	}
	// Hydra subject IS the Kratos identity id; best-effort (L3).
	kratosID, _ := uuid.Parse(tok.Subject)
	identity := BearerIdentity{ClientID: claims.ClientID, ActorID: claims.ActorID, KratosID: kratosID, AAL2: claims.Extra.ACR == "aal2"}
	// Only a device-bound grant carries a family (app.ClaimConsentRequestID); its device is its one Matrix device scope.
	// A family without a readable device leaves the ID empty, which matches no device grant.
	if claims.Extra.ConsentRequestID != uuid.Nil {
		identity.Device = &app.MatrixDevice{ID: matrixDeviceScope(claims.Scopes), Family: claims.Extra.ConsentRequestID}
	}
	if claims.EmailVerified {
		identity.VerifiedEmail = strings.ToLower(claims.Email)
	}
	if !tok.IssuedAt.IsZero() {
		issued := tok.IssuedAt
		identity.IssuedAt = &issued
	}
	seconds := claims.AuthenticatedAt
	if seconds == 0 {
		seconds = claims.Extra.AuthenticatedAt
	}
	if seconds > 0 {
		at := time.Unix(seconds, 0).UTC()
		identity.AuthenticatedAt = &at
	}
	return identity, nil
}

// matrixDeviceScope is the device ID of the one Matrix device scope (Matrix client-server API, OAuth 2.0 device ID
// scope), or empty.
func matrixDeviceScope(scopes []string) string {
	var device string
	for _, scope := range scopes {
		if id, ok := strings.CutPrefix(scope, "urn:matrix:client:device:"); ok {
			if device != "" {
				return ""
			}
			device = id
		}
	}
	return device
}
