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

// roomAnswerTimeout is how long a pass waits for its rooms' loops: one deadline for all of them, the same wait the
// document-deleted consumer gives a room.
var roomAnswerTimeout = 5 * time.Second

type roomSnapshot struct {
	doc     uuid.UUID
	members []sessionGrant
	done    <-chan error
}

// Reauthorize checks the modes held by the snapshotted members, including pending joins.
// Each pass asks every room first and then waits for all of them under one deadline, so silent rooms delay a pass
// once, not once each. A room whose loop does not answer in time does not hold back the others; the pass finishes
// them and then returns an error for the silent ones, so the fact is delivered again and a revocation is not lost.
func (m *Manager) Reauthorize(ctx context.Context, scope domain.AccessScope) error {
	m.mu.Lock()
	rooms := maps.Clone(m.rooms)
	m.mu.Unlock()
	snapshots, silent := snapshotRooms(ctx, scope, rooms)
	pairs := map[domain.LiveAccessPair]struct{}{}
	for _, snap := range snapshots {
		for _, session := range snap.members {
			pairs[domain.LiveAccessPair{Document: snap.doc, Actor: session.actor}] = struct{}{}
		}
	}
	if len(pairs) == 0 {
		return silent
	}
	levels, err := m.deps.LiveAccess(ctx, domain.LiveAccessRequest{Scope: scope, Pairs: slices.Collect(maps.Keys(pairs))})
	if err != nil {
		return err
	}
	return errors.Join(silent, endRevoked(ctx, snapshots, levels))
}

// snapshotRooms collects the matching members of every room, asking all rooms before waiting for any.
func snapshotRooms(ctx context.Context, scope domain.AccessScope, rooms map[model.DocumentID]*Room) (map[*Room]*roomSnapshot, error) {
	wait, cancel := context.WithTimeout(ctx, roomAnswerTimeout)
	defer cancel()
	var silent error
	asked := make(map[*Room]*roomSnapshot, len(rooms))
	for id, room := range rooms {
		document, err := uuid.Parse(string(id))
		if err != nil {
			continue
		}
		snap := &roomSnapshot{doc: document}
		snap.done, err = roomSend(wait, room, command{kind: cmdRun, run: func(r *Room, _ func()) {
			for id, member := range r.members {
				actor := entity.ActorOrAnonymous(*member.actorID)
				if !scope.MatchesActor(actor) {
					continue
				}
				snap.members = append(snap.members, sessionGrant{id, actor, member.mode})
			}
		}})
		if err != nil {
			silent = errors.Join(silent, fmt.Errorf("room %s did not answer: %w", id, err))
			continue
		}
		asked[room] = snap
	}
	for room, snap := range asked {
		if err := roomWait(wait, room, snap.done); err != nil {
			silent = errors.Join(silent, fmt.Errorf("room %s did not answer: %w", snap.doc, err))
			delete(asked, room) // its loop may still fill the snapshot later, so it is no longer read
		}
	}
	return asked, silent
}

// endRevoked ends the sessions whose level lost their mode, asking all rooms before waiting for any.
func endRevoked(ctx context.Context, snapshots map[*Room]*roomSnapshot, levels map[domain.LiveAccessPair]domain.LiveAccessLevel) error {
	wait, cancel := context.WithTimeout(ctx, roomAnswerTimeout)
	defer cancel()
	var silent error
	type ending struct {
		doc  uuid.UUID
		done <-chan error
	}
	asked := make(map[*Room]ending, len(snapshots))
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
		done, err := roomSend(wait, room, command{kind: cmdRun, run: func(r *Room, armIdle func()) {
			for _, id := range ended {
				r.failMemberBarrier(id, "access to this document was revoked")
				r.disconnect(id, model.CodeForbidden)
			}
			r.armIdleIfEmpty(armIdle)
		}})
		if err != nil {
			silent = errors.Join(silent, fmt.Errorf("room %s did not end a revoked session: %w", snap.doc, err))
			continue
		}
		asked[room] = ending{snap.doc, done}
	}
	for room, end := range asked {
		if err := roomWait(wait, room, end.done); err != nil {
			silent = errors.Join(silent, fmt.Errorf("room %s did not end a revoked session: %w", end.doc, err))
		}
	}
	return silent
}

// roomCall waits for the room loop or its teardown.
func roomCall(ctx context.Context, room *Room, cmd command) error {
	done, err := roomSend(ctx, room, cmd)
	if err != nil {
		return err
	}
	return roomWait(ctx, room, done)
}

// roomSend queues a command for the room's loop. The answer arrives on the returned channel, which is nil when the
// room is already gone.
func roomSend(ctx context.Context, room *Room, cmd command) (<-chan error, error) {
	done := make(chan error, 1)
	cmd.done2 = done
	if room.enqueueCtx(ctx, cmd) {
		return done, nil
	}
	if !room.lc.is(stateActive) {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errRoomUnavailable
}

// roomWait waits for the answer to a sent command, the room's teardown or ctx. An answer that is already there counts
// even when ctx has ended, so rooms collected after the shared deadline are not taken for silent ones.
func roomWait(ctx context.Context, room *Room, done <-chan error) error {
	if done == nil {
		return nil
	}
	select {
	case err := <-done:
		return err
	default:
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
