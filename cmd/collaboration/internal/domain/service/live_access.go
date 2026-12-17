package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type sessionGrant struct {
	id    connID
	actor uuid.UUID
	mode  model.CollaboratorMode
}

// roomAnswerTimeout is how long a pass waits for one room's loop, the same wait the document-deleted consumer gives a room.
var roomAnswerTimeout = 5 * time.Second

// Reauthorize checks the modes held by the snapshotted members, including pending joins.
// A room whose loop does not answer in time does not hold back the others; the pass finishes them and then returns
// an error for the silent ones, so the fact is delivered again and a revocation is not lost.
func (m *Manager) Reauthorize(ctx context.Context, scope domain.AccessScope) error {
	m.mu.Lock()
	rooms := maps.Clone(m.rooms)
	m.mu.Unlock()
	type snapshot struct {
		doc     uuid.UUID
		members []sessionGrant
	}
	var silent error
	snapshots := make(map[*Room]snapshot, len(rooms))
	pairs := map[domain.LiveAccessPair]struct{}{}
	for id, room := range rooms {
		document, err := uuid.Parse(string(id))
		if err != nil {
			continue
		}
		snap := snapshot{doc: document}
		callCtx, cancel := context.WithTimeout(ctx, roomAnswerTimeout)
		err = roomCall(callCtx, room, command{kind: cmdRun, run: func(r *Room, _ func()) {
			for id, member := range r.members {
				actor := entity.ActorOrAnonymous(*member.actorID)
				if !scope.MatchesActor(actor) {
					continue
				}
				snap.members = append(snap.members, sessionGrant{id, actor, member.mode})
			}
		}})
		cancel()
		if err != nil {
			silent = errors.Join(silent, fmt.Errorf("room %s did not answer: %w", id, err))
			continue
		}
		for _, session := range snap.members {
			pairs[domain.LiveAccessPair{Document: document, Actor: session.actor}] = struct{}{}
		}
		snapshots[room] = snap
	}
	if len(pairs) == 0 {
		return silent
	}
	levels, err := m.deps.LiveAccess(ctx, domain.LiveAccessRequest{Scope: scope, Pairs: slices.Collect(maps.Keys(pairs))})
	if err != nil {
		return err
	}
	for room, snap := range snapshots {
		var ended []connID
		for _, session := range snap.members {
			level := levels[domain.LiveAccessPair{Document: snap.doc, Actor: session.actor}]
			if level.Loses(session.mode == model.ModeCollaborator) {
				ended = append(ended, session.id)
			}
		}
		if len(ended) == 0 {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, roomAnswerTimeout)
		err := roomCall(callCtx, room, command{kind: cmdRun, run: func(r *Room, armIdle func()) {
			for _, id := range ended {
				r.failMemberBarrier(id, "access to this document was revoked")
				r.disconnect(id, model.CodeForbidden)
			}
			r.armIdleIfEmpty(armIdle)
		}})
		cancel()
		if err != nil {
			silent = errors.Join(silent, fmt.Errorf("room %s did not end a revoked session: %w", snap.doc, err))
		}
	}
	return silent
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
