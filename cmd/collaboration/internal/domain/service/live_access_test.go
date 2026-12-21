package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestReauthorizeIncludesPendingMembersAndSkipsUnrelatedActors(t *testing.T) {
	cfg := fastConfig()
	cfg.SaveDebounce = time.Hour
	mgr, _ := testManager(t, cfg)
	t.Cleanup(mgr.Close)
	ctx := t.Context()
	document, actor := uuid.New(), uuid.New()
	pair := domain.LiveAccessPair{Document: document, Actor: actor}
	id := model.DocumentID(document.String())
	calls := 0
	mgr.deps.LiveAccess = func(_ context.Context, req domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
		calls++
		require.Equal(t, []domain.LiveAccessPair{pair}, req.Pairs)
		return map[domain.LiveAccessPair]domain.LiveAccessLevel{pair: domain.AccessNone}, nil
	}
	require.NoError(t, mgr.PreRegister(ctx, model.Metadata{ID: id, ContentType: model.ContentTypeMemo, Migrated: true}))
	client := newFakeClientWithIdentity(t, actor.String())
	_, _, err := mgr.Join(ctx, JoinRequest{ID: id, Content: model.ContentTypeMemo, Identity: client.identity, Conn: client})
	require.NoError(t, err)

	editor := newFakeClientWithIdentity(t, actor.String())
	editor.joinExisting(mgr, id, model.ContentTypeMemo)
	editor.observeUpdates()
	editor.insertText("pending edit")
	requestDurability(editor, "pending-edit")

	require.NoError(t, mgr.Reauthorize(ctx, domain.AccessScope{Kind: "actor", ID: uuid.New()}))
	require.Zero(t, calls)
	require.Nil(t, barrierOutcome(editor, "pending-edit"))
	require.NoError(t, mgr.Reauthorize(ctx, domain.AccessScope{Kind: "actor", ID: actor}))
	require.Equal(t, 1, calls)
	waitForEnd(t, client)
	waitForEnd(t, editor)
	outcome := barrierOutcome(editor, "pending-edit")
	require.NotNil(t, outcome)
	require.Equal(t, model.ControlPersistFailed, outcome.Kind)
	kinds := editor.controlKinds()
	require.GreaterOrEqual(t, len(kinds), 2)
	require.Equal(t, []model.ControlKind{model.ControlPersistFailed, model.ControlSessionEnd}, kinds[len(kinds)-2:])
	end, told := client.sessionEnd()
	require.NotNil(t, end)
	require.Equal(t, model.CodeForbidden, end.Code)
	require.True(t, told, "the pending member receives the session end before closing")
}

// A busy room delays only itself: while its loop is busy and its queue full, the pass succeeds and the other room ends its
// revoked session. The busy room ends its own once its loop turns.
func TestReauthorizeDoesNotWaitForABusyRoom(t *testing.T) {
	previous := enqueueDeadline
	enqueueDeadline = 10 * time.Millisecond
	t.Cleanup(func() { enqueueDeadline = previous })
	cfg := fastConfig()
	cfg.SaveDebounce = time.Hour
	mgr, _ := testManager(t, cfg)
	t.Cleanup(mgr.Close)
	ctx := t.Context()
	actor, busyDoc, otherDoc := uuid.New(), uuid.New(), uuid.New()
	mgr.deps.LiveAccess = func(_ context.Context, req domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
		levels := map[domain.LiveAccessPair]domain.LiveAccessLevel{}
		for _, pair := range req.Pairs {
			levels[pair] = domain.AccessNone
		}
		return levels, nil
	}
	clients := map[uuid.UUID]*fakeClient{}
	for _, document := range []uuid.UUID{busyDoc, otherDoc} {
		id := model.DocumentID(document.String())
		require.NoError(t, mgr.PreRegister(ctx, model.Metadata{ID: id, ContentType: model.ContentTypeMemo, Migrated: true}))
		client := newFakeClientWithIdentity(t, actor.String())
		_, _, err := mgr.Join(ctx, JoinRequest{ID: id, Content: model.ContentTypeMemo, Identity: client.identity, Conn: client})
		require.NoError(t, err)
		clients[document] = client
	}
	busy, release := make(chan struct{}), make(chan struct{})
	turn := sync.OnceFunc(func() { close(release) })
	t.Cleanup(turn)
	room := mgr.rooms[model.DocumentID(busyDoc.String())]
	require.True(t, room.enqueue(command{kind: cmdRun, done2: make(chan error, 1), run: func(*Room, func()) { close(busy); <-release }}))
	<-busy
	saturateCommandBuffer(room)

	require.NoError(t, mgr.Reauthorize(ctx, domain.AccessScope{Kind: "actor", ID: actor}), "the fact is acknowledged")
	waitForEnd(t, clients[otherDoc])
	time.Sleep(5 * enqueueDeadline) // the full queue refuses the end more than once
	end, _ := clients[busyDoc].sessionEnd()
	require.Nil(t, end, "the busy room has not turned yet")
	turn()
	waitForEnd(t, clients[busyDoc])
}

func waitForEnd(t *testing.T, client *fakeClient) {
	t.Helper()
	waitFor(t, "the revoked session to end", func() bool { end, _ := client.sessionEnd(); return end != nil })
	end, _ := client.sessionEnd()
	require.Equal(t, model.CodeForbidden, end.Code)
}

// A failed batch leaves its pairs unchanged: the other pairs' revocations are still applied and the failure is returned.
func TestReauthorizeActsOnTheBatchesThatAnsweredAndReturnsTheFailure(t *testing.T) {
	cfg := fastConfig()
	cfg.SaveDebounce = time.Hour
	mgr, _ := testManager(t, cfg)
	t.Cleanup(mgr.Close)
	ctx := t.Context()
	actor, revoked, failed := uuid.New(), uuid.New(), uuid.New()
	mgr.deps.LiveAccess = func(_ context.Context, req domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
		levels := map[domain.LiveAccessPair]domain.LiveAccessLevel{}
		for _, pair := range req.Pairs {
			levels[pair] = domain.AccessNone
			if pair.Document == failed {
				levels[pair] = domain.AccessUnchanged
			}
		}
		return levels, errors.New("one batch failed")
	}
	clients := map[uuid.UUID]*fakeClient{}
	for _, document := range []uuid.UUID{revoked, failed} {
		id := model.DocumentID(document.String())
		require.NoError(t, mgr.PreRegister(ctx, model.Metadata{ID: id, ContentType: model.ContentTypeMemo, Migrated: true}))
		client := newFakeClientWithIdentity(t, actor.String())
		_, _, err := mgr.Join(ctx, JoinRequest{ID: id, Content: model.ContentTypeMemo, Identity: client.identity, Conn: client})
		require.NoError(t, err)
		clients[document] = client
	}
	require.Error(t, mgr.Reauthorize(ctx, domain.AccessScope{Kind: "actor", ID: actor}), "the fact comes back for the failed batch")
	waitForEnd(t, clients[revoked]) // the batch that answered still ends its revoked session
	require.Never(t, func() bool { end, _ := clients[failed].sessionEnd(); return end != nil }, 100*time.Millisecond,
		5*time.Millisecond, "the failed batch's session is left alone")
}
