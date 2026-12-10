package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
)

// faultingMetadata fails the save carrying the rejected editor, or commits the first save and loses its reply.
type faultingMetadata struct {
	port.MetadataStore
	commits   []model.Metadata
	reject    uuid.UUID
	loseReply bool
}

func (s *faultingMetadata) Save(_ context.Context, meta model.Metadata) error {
	if slices.Contains(meta.Editors, s.reject) {
		return errors.New("save transaction failed")
	}
	s.commits = append(s.commits, meta)
	if s.loseReply {
		s.loseReply = false
		return errors.New("commit succeeded but the reply was lost")
	}
	return nil
}

func pendingRoom(t *testing.T, store *faultingMetadata, editors ...uuid.UUID) *Room {
	t.Helper()
	room := newBareRoom(t)
	room.content, room.dirty, room.version = model.ContentTypeWhiteboard, true, 3
	room.edited = editors
	room.deps.Metadata = store
	return room
}

// The partial-failure witness: one save carries every pending editor, so a failure on a later editor
// commits nothing; the attempt consumed them, so the retried save records none (at most once, as legacy).
func TestFailedSaveDropsItsEditors(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	store := &faultingMetadata{reject: b}
	room := pendingRoom(t, store, a, b)
	room.persist(t.Context())
	if len(store.commits) != 0 || room.version != 3 || !room.dirty || room.flushFailures != 1 || len(room.edited) != 0 {
		t.Fatalf("commits=%+v version=%d dirty=%v failures=%d pending=%v", store.commits, room.version, room.dirty, room.flushFailures, room.edited)
	}
	room.persist(t.Context())
	if len(store.commits) != 1 || store.commits[0].Version != 4 || len(store.commits[0].Editors) != 0 || room.version != 4 || room.dirty {
		t.Fatalf("commits=%+v version=%d dirty=%v", store.commits, room.version, room.dirty)
	}
}

// A checkpoint that fails before the metadata save has already consumed the pending editors, so the retried save
// records none of them (at most once, as legacy).
func TestFailedCheckpointDropsItsEditors(t *testing.T) {
	store := &faultingMetadata{}
	room := pendingRoom(t, store, uuid.New(), uuid.New())
	outage := newOutageStore()
	room.deps.Checkpoint = outage
	room.persist(t.Context())
	if len(store.commits) != 0 || !room.dirty || room.flushFailures != 1 || len(room.edited) != 0 {
		t.Fatalf("commits=%+v dirty=%v failures=%d pending=%v", store.commits, room.dirty, room.flushFailures, room.edited)
	}
	outage.recover()
	room.persist(t.Context())
	if len(store.commits) != 1 || len(store.commits[0].Editors) != 0 || room.dirty {
		t.Fatalf("commits=%+v dirty=%v", store.commits, room.dirty)
	}
}

// The lost-reply witness: a commit whose reply is lost is retried at the same version without its
// editors, so each connection is recorded once; an editor latched after it rides the next save.
func TestLostReplyRecordsEachEditorOnce(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	store := &faultingMetadata{loseReply: true}
	room := pendingRoom(t, store, a, b)
	room.persist(t.Context())
	room.persist(t.Context())
	if len(store.commits) != 2 || store.commits[0].Version != 4 || store.commits[1].Version != 4 ||
		!slices.Equal(store.commits[0].Editors, []uuid.UUID{a, b}) || len(store.commits[1].Editors) != 0 {
		t.Fatalf("save attempts: %+v", store.commits)
	}
	room.edited, room.dirty = []uuid.UUID{c}, true
	room.persist(t.Context())
	if len(store.commits) != 3 || store.commits[2].Version != 5 || !slices.Equal(store.commits[2].Editors, []uuid.UUID{c}) {
		t.Fatalf("save attempts: %+v", store.commits)
	}
}
