package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/session"
)

type Offer struct {
	ID, Target, Issuer uuid.UUID
	Role               credential.Role
	TargetType         string
	CreatedAt          time.Time
	ExpiresAt          *time.Time
	Uses               *int32
	TokenHash          [sha256.Size]byte
}

type OfferLookup struct {
	Hash                   []byte
	Whiteboard, CourtesyBy uuid.UUID
}

type OfferAdmission struct {
	Privilege  AuthorizationPrivilege
	TargetType string
	GuestOnly  bool
	EntryRole  credential.Role // the entry role the offered role requires, empty where it requires none
}

// OfferGrantState is what a redemption decides on, read before it writes. CanInvite is read only when asked for.
type OfferGrantState struct {
	Held, UsedUp, EntryHeld, CanInvite bool
	Offered, Entry                     OfferRoleCapacity
}

// OfferRoleCapacity is a role's admission for the bearer on the offer's target and its holders against the role's maximum.
type OfferRoleCapacity struct {
	Admitted bool
	Usage    MembershipRoleUsage
}

type OfferTransaction interface {
	BoundAuthorization
	OfferAdmission(context.Context, uuid.UUID, credential.Role) (OfferAdmission, error)
	InsertOffer(context.Context, Offer) error
	FindOffer(context.Context, OfferLookup) (Offer, error)
	ListLiveOffers(context.Context, uuid.UUID) ([]Offer, error)
	// With standing, the issuer's current INVITE on the target is read too.
	OfferGrantState(ctx context.Context, actor uuid.UUID, offer Offer, mode string, entry credential.Role, standing bool) (OfferGrantState, error)
	InsertOfferGuest(context.Context, time.Time) (uuid.UUID, error)
	LinkOfferGuestSession(context.Context, uuid.UUID, string) error
	Credentials() credential.Repository
}

type OfferRepository interface {
	WithOffer(context.Context, func(context.Context, OfferTransaction) error) error
	WithOfferExchange(context.Context, func(context.Context, OfferTransaction) error) error
	ReadOffers(context.Context, func(context.Context, OfferTransaction) error) error
	UpgradeOfferGuest(context.Context, uuid.UUID, uuid.UUID) (bool, error)
}

type OfferService struct {
	Repository       OfferRepository
	Sessions         session.Store
	Policy           session.Policy
	CoreServiceActor uuid.UUID
}

func (s OfferService) Create(ctx context.Context, target uuid.UUID, role credential.Role, expires *time.Time, uses *int32) (Offer, string, error) {
	if err := writer(ctx); err != nil {
		return Offer{}, "", err
	}
	if target == uuid.Nil || role == "" || (uses != nil && *uses < 1) || (expires != nil && !expires.After(time.Now())) {
		return Offer{}, "", domain.ErrInvalid
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // Read always fills the buffer.
	token := base64.RawURLEncoding.EncodeToString(secret)
	offer := Offer{ID: uuid.Must(uuid.NewV7()), Target: target, Issuer: ActorFrom(ctx).Requester,
		Role: role, CreatedAt: time.Now().UTC().Truncate(time.Microsecond), ExpiresAt: expires, Uses: uses, TokenHash: sha256.Sum256(secret)}
	err := s.Repository.WithOffer(ctx, func(ctx context.Context, tx OfferTransaction) error {
		admission, err := tx.OfferAdmission(ctx, target, role)
		if err != nil {
			return err
		}
		if err := requireDecisions(ctx, tx, []AuthorizationDemand{{target, admission.Privilege}}); err != nil {
			return err
		}
		offer.TargetType = admission.TargetType
		return tx.InsertOffer(ctx, offer)
	})
	if err != nil {
		return Offer{}, "", err
	}
	return offer, token, nil
}

type OfferExchange struct {
	Actor, Target uuid.UUID
	NewSession    string
}

func (s OfferService) Exchange(ctx context.Context, token string, whiteboard uuid.UUID) (OfferExchange, error) {
	if (token == "") == (whiteboard == uuid.Nil) {
		return OfferExchange{}, domain.ErrInvalid
	}
	lookup := OfferLookup{Whiteboard: whiteboard, CourtesyBy: s.CoreServiceActor}
	if token != "" {
		secret, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(secret) != 32 {
			return OfferExchange{}, domain.ErrInvalid
		}
		hash := sha256.Sum256(secret)
		lookup.Hash = hash[:]
	}
	caller := ActorFrom(ctx)
	result := OfferExchange{Actor: caller.Effective}
	err := s.Repository.WithOfferExchange(ctx, func(ctx context.Context, tx OfferTransaction) error {
		offer, err := tx.FindOffer(ctx, lookup)
		if err != nil {
			return fmt.Errorf("find offer: %w", err)
		}
		admission, err := tx.OfferAdmission(ctx, offer.Target, offer.Role)
		if err != nil {
			return fmt.Errorf("offer eligibility: %w", err)
		}
		result.Target = offer.Target
		if caller.Anonymous {
			if err := s.issueGuest(ctx, tx, &result); err != nil {
				return err
			}
		}
		mode, entry := "invite", admission.EntryRole
		if admission.GuestOnly {
			// D12 lets the admitted bearer hold this already-offerable guest role: a guest link is no invitation, so it gives
			// no entry role and has no standing to check.
			mode, entry = "", ""
		}
		return grantOffer(ctx, tx, offer, result.Actor, mode, entry)
	})
	if err != nil {
		if result.NewSession != "" {
			// The tombstone is written even after the request is cancelled. The session store's Redis client ends it: it
			// puts its own read and write timeouts on the socket whatever the context carries (go-redis's defaults, as
			// Core sets only the address), and it is closed with the process.
			err = errors.Join(err, s.Sessions.Destroy(context.WithoutCancel(ctx), result.NewSession, "offer_exchange_failed"))
		}
		return OfferExchange{}, err
	}
	return result, nil
}

func (s OfferService) issueGuest(ctx context.Context, tx OfferTransaction, result *OfferExchange) error {
	var err error
	result.Actor, err = tx.InsertOfferGuest(ctx, time.Now().Add(s.Policy.GuestAbsoluteTTL))
	if err != nil {
		return err
	}
	result.NewSession, err = s.Policy.IssueGuest(ctx, s.Sessions, result.Actor)
	if err != nil {
		return err
	}
	return tx.LinkOfferGuestSession(ctx, result.Actor, result.NewSession)
}

// grantOffer gives the bearer what a link offers, as an accepted invitation does: a role that requires the target's entry role
// comes with the entry role, and only while the link's issuer still holds INVITE on the target; otherwise, or when the
// role's maximum is reached, the bearer gets the entry role alone. So does the issuer redeeming their own link, as an invitation
// an actor makes to itself withholds its extra roles. The issuer's standing is read once, before the writes and without a lock:
// a revocation of it committed meanwhile leaves the bearer what redeeming just before that revocation would have, because a
// credential keeps no tie to its issuer's standing. Either order is a valid outcome and nothing fails, so it is not a race.
func grantOffer(ctx context.Context, tx OfferTransaction, offer Offer, actor uuid.UUID, mode string, entry credential.Role) error {
	if entry == offer.Role {
		entry = ""
	}
	standing := entry != "" && actor != offer.Issuer
	state, err := tx.OfferGrantState(ctx, actor, offer, mode, entry, standing)
	if err != nil || state.Held {
		return err
	}
	if state.UsedUp {
		return domain.ErrNotFound
	}
	if entry == "" {
		return grantOfferRole(ctx, tx, offer, actor, offer.Role, state.Offered)
	}
	if !state.EntryHeld {
		if err := grantOfferRole(ctx, tx, offer, actor, entry, state.Entry); err != nil {
			return err
		}
	}
	if !standing || !state.CanInvite {
		return nil
	}
	if !state.Offered.Admitted {
		return domain.ErrForbidden
	}
	if state.Offered.Usage.Limited && state.Offered.Usage.Usage >= int64(state.Offered.Usage.Limit) {
		return nil
	}
	err = writeOfferRole(ctx, tx, offer, actor, offer.Role)
	if errors.Is(err, kind.ErrRoleCapacity) {
		return nil
	}
	return err
}

func grantOfferRole(ctx context.Context, tx OfferTransaction, offer Offer, actor uuid.UUID, role credential.Role, capacity OfferRoleCapacity) error {
	if err := capacity.Usage.check(capacity.Admitted); err != nil {
		return err
	}
	return writeOfferRole(ctx, tx, offer, actor, role)
}

func writeOfferRole(ctx context.Context, tx OfferTransaction, offer Offer, actor uuid.UUID, role credential.Role) error {
	return tx.Credentials().Grant(ctx, &credential.Credential{ActorID: actor, ResourceID: offer.Target,
		Role: role, GrantedVia: &offer.ID, ExpiresAt: offer.ExpiresAt, IssuedBy: &offer.Issuer})
}

func (s OfferService) List(ctx context.Context, target uuid.UUID) ([]Offer, error) {
	var offers []Offer
	err := s.Repository.ReadOffers(ctx, func(ctx context.Context, tx OfferTransaction) error {
		if err := requireDecisions(ctx, tx, []AuthorizationDemand{{target, "PUBLIC_SHARE"}}); err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			return err
		}
		var err error
		offers, err = tx.ListLiveOffers(ctx, target)
		return err
	})
	return offers, err
}

func (s OfferService) UpgradeGuest(ctx context.Context, handle string, user uuid.UUID) error {
	guest, err := s.Sessions.Get(ctx, handle)
	var terminated *session.TerminatedError
	if errors.Is(err, domain.ErrNotFound) || errors.As(err, &terminated) {
		return nil
	}
	if err != nil {
		return err
	}
	if !guest.LiveAt(time.Now()) || guest.Sub != uuid.Nil {
		return nil
	}
	if _, err := s.Repository.UpgradeOfferGuest(ctx, guest.ActorID, user); err != nil {
		return err
	}
	return s.Sessions.Destroy(ctx, handle, "guest_upgrade")
}
