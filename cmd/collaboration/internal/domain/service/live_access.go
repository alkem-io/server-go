package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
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
}

// Reauthorize checks the modes held by the snapshotted members, including pending joins.
// Every room is asked at once under one deadline, so silent rooms delay a pass once, not once each. A room whose loop
// does not answer in time does not hold back the others; the pass finishes them and then returns an error for the
// silent ones, so the fact is delivered again and a revocation is not lost.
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
	if levels == nil {
		return errors.Join(silent, err)
	}
	return errors.Join(silent, err, endRevoked(ctx, snapshots, levels)) // a failed batch left its pairs unchanged
}

// askRooms runs one command in each room from its own goroutine, all under one deadline. Its answers are in the order of
// rooms: nil for a room that answered or is gone.
func askRooms(ctx context.Context, rooms []*Room, command func(int) command) []error {
	wait, cancel := context.WithTimeout(ctx, roomAnswerTimeout)
	defer cancel()
	answers := make([]error, len(rooms))
	var asked sync.WaitGroup
	for i, room := range rooms {
		asked.Go(func() { answers[i] = roomCall(wait, room, command(i)) })
	}
	asked.Wait()
	return answers
}

// snapshotRooms collects the matching members of every room that answers.
func snapshotRooms(ctx context.Context, scope domain.AccessScope, rooms map[model.DocumentID]*Room) (map[*Room]*roomSnapshot, error) {
	var asked []*Room
	var snaps []*roomSnapshot
	for id, room := range rooms {
		if document, err := uuid.Parse(string(id)); err == nil {
			asked, snaps = append(asked, room), append(snaps, &roomSnapshot{doc: document})
		}
	}
	answers := askRooms(ctx, asked, func(i int) command {
		return command{kind: cmdRun, run: func(r *Room, _ func()) {
			for id, member := range r.members {
				actor := entity.ActorOrAnonymous(*member.actorID)
				if scope.MatchesActor(actor) {
					snaps[i].members = append(snaps[i].members, sessionGrant{id, actor, member.mode})
				}
			}
		}}
	})
	var silent error
	snapshots := make(map[*Room]*roomSnapshot, len(asked))
	for i, room := range asked {
		if answers[i] != nil { // its loop may still fill the snapshot later, so it is no longer read
			silent = errors.Join(silent, fmt.Errorf("room %s did not answer: %w", snaps[i].doc, answers[i]))
			continue
		}
		snapshots[room] = snaps[i]
	}
	return snapshots, silent
}

// endRevoked ends the sessions whose level lost their mode.
func endRevoked(ctx context.Context, snapshots map[*Room]*roomSnapshot, levels map[domain.LiveAccessPair]domain.LiveAccessLevel) error {
	var asked []*Room
	var docs []uuid.UUID
	var ended [][]connID
	for room, snap := range snapshots {
		var revoked []connID
		for _, session := range snap.members {
			level := levels[domain.LiveAccessPair{Document: snap.doc, Actor: session.actor}]
			if level.Loses(session.mode == model.ModeCollaborator) {
				revoked = append(revoked, session.id)
			}
		}
		if len(revoked) > 0 {
			asked, docs, ended = append(asked, room), append(docs, snap.doc), append(ended, revoked)
		}
	}
	answers := askRooms(ctx, asked, func(i int) command {
		return command{kind: cmdRun, run: func(r *Room, armIdle func()) {
			for _, id := range ended[i] {
				r.failMemberBarrier(id, "access to this document was revoked")
				r.disconnect(id, model.CodeForbidden)
			}
			r.armIdleIfEmpty(armIdle)
		}}
	})
	var silent error
	for i, err := range answers {
		if err != nil {
			silent = errors.Join(silent, fmt.Errorf("room %s did not end a revoked session: %w", docs[i], err))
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
