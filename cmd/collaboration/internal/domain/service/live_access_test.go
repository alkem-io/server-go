package service

import (
	"context"
	"sync/atomic"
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

// epochAuthZ starts a revocation pass after the first check of the first admission,
// then answers the way the committed access reads: read only.
type epochAuthZ struct {
	mgr   *Manager
	calls atomic.Int32
}

func (a *epochAuthZ) Evaluate(_ context.Context, _ model.Identity, _ model.DocumentID, p model.Privilege) (model.AuthDecision, error) {
	call := a.calls.Add(1)
	if call == 1 {
		a.mgr.accessEpoch.Add(1)
	}
	return model.AuthDecision{Allowed: call <= 2 || p == model.PrivilegeRead}, nil
}

func TestJoinOverlappingARevocationPassIsAdmittedAgain(t *testing.T) {
	mgr, _ := testManager(t, fastConfig())
	t.Cleanup(mgr.Close)
	ctx := t.Context()
	id := model.DocumentID(uuid.NewString())
	authz := &epochAuthZ{mgr: mgr}
	mgr.deps.AuthZ = authz
	require.NoError(t, mgr.PreRegister(ctx, model.Metadata{ID: id, ContentType: model.ContentTypeMemo, Migrated: true}))
	client := newFakeClientWithIdentity(t, uuid.NewString())
	_, _, err := mgr.Join(ctx, JoinRequest{ID: id, Content: model.ContentTypeMemo, Identity: client.identity, Conn: client})
	require.NoError(t, err)
	require.EqualValues(t, 4, authz.calls.Load(), "both privileges are read again")
	var modes []model.CollaboratorMode
	require.NoError(t, roomCall(ctx, mgr.rooms[id], command{kind: cmdRun, run: func(r *Room, _ func()) {
		for _, member := range r.members {
			modes = append(modes, member.mode)
		}
	}}))
	require.Equal(t, []model.CollaboratorMode{model.ModeViewer}, modes, "the first admission left and the second keeps the committed mode")
}
