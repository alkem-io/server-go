package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain"
)

// SetMatrixRoomAvatar changes the file slot and locator inside the authorized group writer's transaction.
// A nil locator clears the slot. Existing group profiles are kept when their avatar is cleared.
func (s *BoundStore) SetMatrixRoomAvatar(ctx context.Context, room uuid.UUID, locator *uuid.UUID) (uuid.UUID, error) {
	previous, err := s.q.CurrentMatrixRoomAvatar(ctx, room)
	if errors.Is(err, pgx.ErrNoRows) {
		if locator == nil {
			return uuid.Nil, nil
		}
		err = s.q.AddMatrixRoomProfile(ctx, room)
	}
	if err != nil {
		return uuid.Nil, err
	}
	var current, displaced uuid.UUID
	if locator != nil {
		current = *locator
		if current == previous.Locator && current != uuid.Nil {
			return current, nil
		}
		displaced, err = s.attachMatrixRoomAvatar(ctx, room, current)
	} else if previous.File != nil {
		var slot sqlc.SetProfileSlotFileRow
		slot, err = s.q.SetProfileSlotFile(ctx, sqlc.SetProfileSlotFileParams{Owner: room, Slot: "avatar"})
		displaced = slot.Displaced
	}
	if err != nil {
		return uuid.Nil, err
	}
	retired, err := s.q.RetireSupersededMatrixRoomAvatars(ctx, room)
	if err != nil {
		return uuid.Nil, err
	}
	if displaced != uuid.Nil && !slices.Contains(retired, displaced) {
		retired = append(retired, displaced)
	}
	return current, s.releaseOwnerFiles(ctx, room, retired...)
}

// attachMatrixRoomAvatar adopts a staged locator and returns the displaced slot file for release after locator retirement.
func (s *BoundStore) attachMatrixRoomAvatar(ctx context.Context, room, locator uuid.UUID) (uuid.UUID, error) {
	source, err := s.q.FindStagedMatrixRoomAvatar(ctx, locator)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, domain.ErrNotFound
	}
	if err != nil {
		return uuid.Nil, err
	}
	if !strings.HasPrefix(source.Mime, "image/") {
		return uuid.Nil, domain.ErrInvalid
	}
	readable, err := s.ReadableFileSources(ctx, []uuid.UUID{source.ID})
	if err != nil {
		return uuid.Nil, err
	}
	if len(readable) == 0 {
		return uuid.Nil, domain.ErrNotFound
	}
	copies, err := s.CopyFiles(ctx, room, readable)
	if err != nil {
		return uuid.Nil, err
	}
	file, ok := copies[source.ID]
	if !ok {
		return uuid.Nil, domain.ErrNotFound
	}
	slot, err := s.q.SetProfileSlotFile(ctx, sqlc.SetProfileSlotFileParams{Owner: room, Slot: "avatar", File: &file})
	if err != nil {
		return uuid.Nil, mapErr(err)
	}
	if err := ownFiles(ctx, s.q, sqlc.ReferenceAdmittedFilesParams{Owner: room, Files: []uuid.UUID{file}}); err != nil {
		return uuid.Nil, err
	}
	updated, err := s.q.AdoptMatrixRoomAvatar(ctx, sqlc.AdoptMatrixRoomAvatarParams{
		Room: room, Locator: locator, SourceFile: source.ID, AvatarFile: file,
	})
	if err == nil && updated == 0 {
		return uuid.Nil, domain.ErrNotFound
	}
	return slot.Displaced, err
}
