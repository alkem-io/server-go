package service

import (
	"context"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// sessionGrant is one member's session as its room published it.
type sessionGrant struct {
	id      connID
	actorID *uuid.UUID
	mode    model.CollaboratorMode
}

// publishGrants lets an access recheck read the members without the room loop. Only the loop calls it.
func (r *Room) publishGrants() {
	grants := make([]sessionGrant, 0, len(r.members))
	for id, member := range r.members {
		grants = append(grants, sessionGrant{id, member.actorID, member.mode})
	}
	r.grants.Store(&grants)
}

type liveSession struct {
	room  *Room
	id    connID
	pair  domain.LiveAccessPair
	write bool
}

// Reauthorize checks the modes held by the members of every room, including pending joins, and hands each room the
// sessions to end. It waits for no room's loop: a busy room ends its sessions when its loop next turns and delays only
// itself. A member that joins after its room was read is checked by its own join (recheckJoined). An error means some
// pairs got no answer, so the fact is delivered again.
func (m *Manager) Reauthorize(ctx context.Context, scope domain.AccessScope) error {
	m.mu.Lock()
	rooms := maps.Clone(m.rooms)
	m.mu.Unlock()
	var sessions []liveSession
	pairs := map[domain.LiveAccessPair]struct{}{}
	for id, room := range rooms {
		document, err := uuid.Parse(string(id))
		grants := room.grants.Load()
		if err != nil || grants == nil { // nil: nobody has joined yet
			continue
		}
		for _, grant := range *grants {
			pair := domain.LiveAccessPair{Document: document, Actor: entity.ActorOrAnonymous(*grant.actorID)}
			if scope.MatchesActor(pair.Actor) {
				sessions = append(sessions, liveSession{room, grant.id, pair, grant.mode == model.ModeCollaborator})
				pairs[pair] = struct{}{}
			}
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	levels, err := m.deps.LiveAccess(ctx, domain.LiveAccessRequest{Scope: scope, Pairs: slices.Collect(maps.Keys(pairs))})
	if levels == nil {
		return err
	}
	revoked := map[*Room][]connID{}
	for _, session := range sessions {
		if levels[session.pair].Loses(session.write) { // a failed batch left its pairs unchanged
			revoked[session.room] = append(revoked[session.room], session.id)
		}
	}
	for room, ids := range revoked {
		go room.endRevoked(ids)
	}
	return err
}

// endRevoked queues the end of these sessions on the room loop, trying again while the queue is full. A room that is no
// longer active ends every session in its teardown.
func (r *Room) endRevoked(ids []connID) {
	end := command{kind: cmdRun, run: func(r *Room, armIdle func()) {
		for _, id := range ids {
			r.failMemberBarrier(id, "access to this document was revoked")
			r.disconnect(id, model.CodeForbidden)
		}
		r.armIdleIfEmpty(armIdle)
	}}
	for !r.enqueue(end) && r.lc.is(stateActive) {
	}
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
