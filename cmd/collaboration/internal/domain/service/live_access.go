package service

import (
	"context"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/internal/app"
)

// Reauthorize checks the modes held by the snapshotted members, including pending joins.
func (m *Manager) Reauthorize(ctx context.Context, scope app.AccessScope) error {
	m.mu.Lock()
	rooms := maps.Clone(m.rooms)
	m.mu.Unlock()
	snapshots := make(map[*Room][]sessionGrant, len(rooms))
	pairs := map[app.LiveAccessPair]struct{}{}
	for id, room := range rooms {
		document, err := uuid.Parse(string(id))
		if err != nil {
			return err
		}
		var sessions []sessionGrant
		if err := roomCall(ctx, room, command{kind: cmdSessions, sessions: &sessions}); err != nil {
			return err
		}
		for _, session := range sessions {
			if scope.Kind == "actor" && session.actor != scope.ID {
				continue
			}
			session.document = document
			pairs[app.LiveAccessPair{Document: document, Actor: session.actor}] = struct{}{}
			snapshots[room] = append(snapshots[room], session)
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	levels, err := m.deps.LiveAccess(ctx, app.LiveAccessRequest{Scope: scope, Pairs: slices.Collect(maps.Keys(pairs))})
	if err != nil {
		return err
	}
	for room, sessions := range snapshots {
		var ended []connID
		for _, session := range sessions {
			level := levels[app.LiveAccessPair{Document: session.document, Actor: session.actor}]
			if level.Loses(session.mode == model.ModeCollaborator) {
				ended = append(ended, session.id)
			}
		}
		if len(ended) > 0 {
			if err := roomCall(ctx, room, command{kind: cmdForbid, forbid: ended}); err != nil {
				return err
			}
		}
	}
	return nil
}

// roomCall waits for the room loop or its teardown.
func roomCall(ctx context.Context, room *Room, cmd command) error {
	done := make(chan error, 1)
	cmd.done2 = done
	if !room.enqueueCtx(ctx, cmd) {
		if !room.lc.is(stateActive) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return errRoomUnavailable
	}
	select {
	case err := <-done:
		return err
	case <-room.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
