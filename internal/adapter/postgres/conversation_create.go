package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) WriteConversationRoom(ctx context.Context, in app.CreateConversationInput) (uuid.UUID, error) {
	// Gateway admission has verified the login and device. The room transaction uses the intent's acting pair.
	id, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (uuid.UUID, error) {
		return bound.openOrCreateConversation(ctx, in)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "uq_room_direct_pair" {
			return uuid.Nil, domain.ErrConflict
		}
		return uuid.Nil, fmt.Errorf("create conversation room: %w", err)
	}
	return id, nil
}

func (s *BoundStore) openOrCreateConversation(ctx context.Context, in app.CreateConversationInput) (uuid.UUID, error) {
	admission, err := s.q.CheckConversationCreation(ctx, in.Invitees)
	if err != nil {
		return uuid.Nil, err
	}
	if !admission.Allowed || len(admission.Invitees) == 0 {
		return uuid.Nil, domain.ErrForbidden
	}
	detail := map[string]any{"kind": "group", "pair_key": nil}
	if in.Direct {
		existing, err := s.q.FindDirectConversation(ctx, sqlc.FindDirectConversationParams{
			Parent: admission.ParentID, Invitee: admission.Invitees[0],
		})
		if err != nil {
			return uuid.Nil, err
		}
		if existing.ID != uuid.Nil {
			return s.rejoinDirectConversation(ctx, existing)
		}
		detail["kind"], detail["pair_key"] = "direct", existing.PairKey
	}
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, fmt.Errorf("allocate conversation room: %w", err)
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return uuid.Nil, err
	}
	return id, s.createConversationRoom(ctx, id, in, admission, raw)
}

func (s *BoundStore) rejoinDirectConversation(ctx context.Context, existing sqlc.FindDirectConversationRow) (uuid.UUID, error) {
	if existing.Joined {
		return uuid.Nil, domain.ErrConflict
	}
	granted, err := s.q.GrantConversationParticipants(ctx, sqlc.GrantConversationParticipantsParams{
		Room: existing.ID, Direct: true, Invitees: []uuid.UUID{}, Issuer: app.AttributedActor(ctx), WakeChannel: pgscope.NativeStreamChannel,
	})
	if err != nil {
		return uuid.Nil, err
	}
	if granted == 0 {
		return uuid.Nil, domain.ErrConflict
	}
	// The rejoin follows the rejoiner's leave in the timeline, so the member a client applies last is the current one.
	if err := s.recordConversationMembership(ctx, existing.ID, app.VerdictActor(ctx), "join"); err != nil {
		return uuid.Nil, err
	}
	return existing.ID, nil
}

func (s *BoundStore) createConversationRoom(ctx context.Context, id uuid.UUID, in app.CreateConversationInput, admission sqlc.CheckConversationCreationRow, detail []byte) error {
	var name, topic *string
	if in.Name != "" {
		name = &in.Name
	}
	if in.Topic != "" {
		topic = &in.Topic
	}
	author := app.AttributedActor(ctx)
	if err := s.q.InsertConversationRoom(ctx, sqlc.InsertConversationRoomParams{
		Room: id, Parent: admission.ParentID, Author: author, DisplayName: name, Tagline: topic, Detail: detail,
	}); err != nil {
		return err
	}
	if in.AvatarLocator != uuid.Nil {
		if _, err := s.SetMatrixRoomAvatar(ctx, id, &in.AvatarLocator); err != nil {
			return err
		}
	}
	_, err := s.q.GrantConversationParticipants(ctx, sqlc.GrantConversationParticipantsParams{
		Room: id, Direct: in.Direct, Invitees: admission.Invitees, Issuer: author, WakeChannel: pgscope.NativeStreamChannel,
	})
	return err
}
