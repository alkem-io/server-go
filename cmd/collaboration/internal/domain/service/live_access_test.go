package service

import (
	"context"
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
