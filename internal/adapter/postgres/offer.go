package postgres

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type offerTransaction struct{ *transaction }

func (s *Store) WithOffer(ctx context.Context, fn func(context.Context, app.OfferTransaction) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, store *BoundStore) error {
		return fn(ctx, &offerTransaction{&transaction{BoundStore: store}})
	})
}

func (s *Store) ReadOffers(ctx context.Context, fn func(context.Context, app.OfferTransaction) error) error {
	return s.WithReadTransaction(ctx, func(ctx context.Context, store *BoundStore) error {
		return fn(ctx, &offerTransaction{&transaction{BoundStore: store}})
	})
}

func (s *Store) WithOfferExchange(ctx context.Context, fn func(context.Context, app.OfferTransaction) error) error {
	return mapErr(s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		return fn(ctx, &offerTransaction{&transaction{BoundStore: s.BindView(view)}})
	}))
}

func (t *offerTransaction) OfferAdmission(ctx context.Context, target uuid.UUID, role credential.Role) (app.OfferAdmission, error) {
	row, err := t.q.OfferAdmission(ctx, sqlc.OfferAdmissionParams{Target: target, Role: string(role)})
	return app.OfferAdmission{Privilege: app.AuthorizationPrivilege(row.Privilege), TargetType: row.TargetType,
		GuestOnly: row.GuestOnly, EntryRole: credential.Role(row.EntryRole)}, mapErr(err)
}

// The exchange runs as platform work. The holders check uses the issuer as its bound identity.
func (t *offerTransaction) OfferedRoleAdmission(ctx context.Context, actor uuid.UUID, offer app.Offer) (app.OfferedRoleAdmission, error) {
	if err := pgscope.SetActorContext(ctx, t.db, app.ActingIdentity{Requester: offer.Issuer, Effective: offer.Issuer}); err != nil {
		return app.OfferedRoleAdmission{}, mapErr(err)
	}
	row, err := t.q.OfferedRoleAdmission(ctx, sqlc.OfferedRoleAdmissionParams{
		Target: offer.Target, Issuer: offer.Issuer, Actor: actor, Role: string(offer.Role), Offer: offer.ID,
	})
	return app.OfferedRoleAdmission{CanInvite: row.CanInvite, Declared: row.Declared,
		Usage: app.MembershipRoleUsage{Limit: row.MaxHolders, Limited: row.Limited, Usage: row.Usage}}, mapErr(err)
}

func (t *offerTransaction) InsertOffer(ctx context.Context, offer app.Offer) error {
	return mapErr(t.q.InsertOffer(ctx, sqlc.InsertOfferParams{ID: offer.ID, Target: offer.Target, Issuer: offer.Issuer,
		Role: string(offer.Role), CreatedAt: offer.CreatedAt, SecretHash: offer.TokenHash[:], Deadline: offer.ExpiresAt, Uses: offer.Uses}))
}

func (t *offerTransaction) FindOffer(ctx context.Context, key app.OfferLookup) (app.Offer, error) {
	var whiteboard *uuid.UUID
	if key.Whiteboard != uuid.Nil {
		whiteboard = &key.Whiteboard
	}
	row, err := t.q.FindOffer(ctx, sqlc.FindOfferParams{SecretHash: key.Hash, Whiteboard: whiteboard, CourtesyBy: key.CourtesyBy})
	return app.Offer{ID: row.ID, Target: row.Target, Issuer: row.Issuer, Role: credential.Role(row.Role),
		ExpiresAt: row.ExpiresAt}, mapErr(err)
}

func (t *offerTransaction) OfferGrantState(ctx context.Context, actor uuid.UUID, offer app.Offer, entry credential.Role) (app.OfferGrantState, error) {
	if entry != "" {
		row, err := t.q.OfferBearersGrantState(ctx, sqlc.OfferBearersGrantStateParams{
			Actor: actor, Offer: offer.ID, Target: offer.Target, EntryRole: string(entry),
		})
		return app.OfferGrantState{Held: row.Held, UsedUp: row.UsedUp, EntryHeld: row.EntryHeld}, mapErr(err)
	}
	row, err := t.q.OfferGrantState(ctx, sqlc.OfferGrantStateParams{Actor: actor, Offer: offer.ID})
	return app.OfferGrantState{Held: row.Held, UsedUp: row.UsedUp}, mapErr(err)
}

func (t *offerTransaction) InsertOfferGuest(ctx context.Context, deadline time.Time) (uuid.UUID, error) {
	id, err := t.q.InsertOfferGuest(ctx, deadline)
	return id, mapErr(err)
}

func (t *offerTransaction) LinkOfferGuestSession(ctx context.Context, guest uuid.UUID, handle string) error {
	return mapErr(t.q.LinkOfferGuestSession(ctx, sqlc.LinkOfferGuestSessionParams{ID: guest, Handle: handle}))
}

func (s *Store) SweepOffers(ctx context.Context) error {
	previous := s.offerSweepAt.Load()
	var sweptAt time.Time
	err := s.source.Write(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		return s.BindView(view).writeAccessChanges(ctx, func(ctx context.Context, bound *BoundStore) error {
			swept, err := bound.q.SweepOffers(ctx, previous)
			if err != nil {
				return err
			}
			sweptAt = swept.SweptAt
			if previous == nil || slices.ContainsFunc(swept.HolderTypes, func(holder string) bool { return s.registry.lendingTypes[holder] }) {
				// The first sweep of this process catches deadlines crossed during downtime.
				bound.recordAccessChange(accessSubtree, entity.PlatformID)
			} else {
				bound.recordAccessChange(accessSubtree, swept.Targets...)
				bound.recordAccessChange(accessActor, swept.Actors...)
			}
			_, err = bound.revokeEntryDependents(ctx, swept.LostActors, swept.LostResources, swept.LostRoles)
			return err
		})
	})
	if err != nil {
		return mapErr(err)
	}
	s.offerSweepAt.Store(&sweptAt)
	return nil
}

func (t *offerTransaction) ListLiveOffers(ctx context.Context, target uuid.UUID) ([]app.Offer, error) {
	rows, err := t.q.ListLiveOffers(ctx, target)
	if err != nil {
		return nil, mapErr(err)
	}
	offers := make([]app.Offer, 0, len(rows))
	for _, row := range rows {
		offers = append(offers, app.Offer{ID: row.ID, Target: target, TargetType: "document", Issuer: row.Issuer, Role: credential.Role(row.Role),
			CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt})
	}
	return offers, nil
}

func (s *Store) UpgradeOfferGuest(ctx context.Context, guest, user uuid.UUID) (bool, error) {
	ctx = app.WithActor(ctx, app.ActorContext{Requester: user, Effective: user})
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		upgraded, err := bound.q.UpgradeOfferGuest(ctx, sqlc.UpgradeOfferGuestParams{Guest: guest, Member: user})
		if upgraded {
			bound.recordAccessChange(accessActor, guest)
		}
		return upgraded, err
	})
}
