package service

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

// actorAuthZ answers per actor and privilege, can be switched mid-test, and
// records how it was called: how many calls, the peak in flight, and whether any
// call still running after the scripted error saw a cancelled context.
type actorAuthZ struct {
	mu       sync.Mutex
	verdicts map[uuid.UUID][2]bool // read, write
	failFor  *uuid.UUID
	stallFor *uuid.UUID // its calls wait for their context to end
	delay    time.Duration

	calls, inFlight, peak int
	failed                bool
	cancelledAfterFailure bool
}

func newActorAuthZ() *actorAuthZ {
	return &actorAuthZ{verdicts: make(map[uuid.UUID][2]bool)}
}

func (a *actorAuthZ) set(actor uuid.UUID, read, write bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.verdicts[actor] = [2]bool{read, write}
}

func (a *actorAuthZ) Authenticate(context.Context, string) (model.Identity, error) {
	return model.Identity{}, nil
}

func (a *actorAuthZ) Evaluate(ctx context.Context, identity model.Identity, _ model.DocumentID, p model.Privilege) (model.AuthDecision, error) {
	actor := *identity.ActorID
	a.mu.Lock()
	a.calls++
	a.inFlight++
	a.peak = max(a.peak, a.inFlight)
	delay := a.delay
	fail := a.failFor != nil && *a.failFor == actor
	if a.stallFor != nil && *a.stallFor == actor {
		delay = time.Hour
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.inFlight--
		a.mu.Unlock()
	}()

	if fail {
		a.mu.Lock()
		a.failed = true
		a.mu.Unlock()
		return model.AuthDecision{}, errors.New("core unavailable")
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failed && ctx.Err() != nil {
		a.cancelledAfterFailure = true
	}
	if err := ctx.Err(); err != nil {
		return model.AuthDecision{}, err
	}
	verdict := a.verdicts[actor]
	if p == model.PrivilegeRead {
		return model.AuthDecision{Allowed: verdict[0]}, nil
	}
	return model.AuthDecision{Allowed: verdict[1]}, nil
}

func (a *actorAuthZ) counts() (calls, peak int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls, a.peak
}

// reauthorizeRoom builds a Manager on the fake and registers one memo whose
// license decision is multiUser.
func reauthorizeRoom(t *testing.T, authz *actorAuthZ, cfg RoomConfig, doc model.DocumentID, multiUser bool) *Manager {
	t.Helper()
	deps := newTestDeps()
	deps.Auth, deps.AuthZ = authz, authz
	mgr := NewManager(context.Background(), deps.Deps, cfg, nil, zap.NewNop())
	t.Cleanup(mgr.Close)
	if err := mgr.PreRegister(context.Background(), model.Metadata{
		ID: doc, ContentType: model.ContentTypeMemo, IsMultiUser: &multiUser,
	}); err != nil {
		t.Fatalf("pre-register: %v", err)
	}
	return mgr
}

// joinAs connects a new client for actor, whose verdict the fake must already hold.
func joinAs(t *testing.T, mgr *Manager, doc model.DocumentID, actor uuid.UUID) *fakeClient {
	t.Helper()
	c := newFakeClientWithIdentity(t, actor.String())
	c.joinExisting(mgr, doc, model.ContentTypeMemo)
	c.observeUpdates()
	return c
}

// endedForbidden asserts c got session-end forbidden/member/terminal before its close.
func endedForbidden(t *testing.T, who string, c *fakeClient) {
	t.Helper()
	end, told := c.sessionEnd()
	if end == nil || end.Code != model.CodeForbidden {
		t.Fatalf("%s: session end = %+v, want %s", who, end, model.CodeForbidden)
	}
	if !told {
		t.Fatalf("%s: the connection was closed before the session-end control arrived", who)
	}
	i := slices.IndexFunc(controlMessages(c), func(m model.ControlMessage) bool { return m.Kind == model.ControlSessionEnd })
	got := controlMessages(c)[i]
	if got.Code != model.CodeForbidden || got.Scope != model.ScopeMember || got.Disposition != model.DispositionTerminal {
		t.Fatalf("%s: session-end control = %+v, want forbidden/member/terminal", who, got)
	}
}

func stillOpen(t *testing.T, who string, c *fakeClient) {
	t.Helper()
	if end, _ := c.sessionEnd(); end != nil || hasControlKind(c, model.ControlSessionEnd) {
		t.Fatalf("%s was ended (%+v); its access still holds", who, end)
	}
}

func TestReauthorizeEndsTheSessionThatLostWrite(t *testing.T) {
	const doc model.DocumentID = "reauthorize-lost-write"
	cfg := fastConfig()
	cfg.SaveDebounce = time.Hour // keep the guest's durability request outstanding
	authz := newActorAuthZ()
	guestID, memberID := uuid.New(), uuid.New()
	authz.set(guestID, true, true)
	authz.set(memberID, true, true)
	mgr := reauthorizeRoom(t, authz, cfg, doc, true)

	guest := joinAs(t, mgr, doc, guestID)
	member := joinAs(t, mgr, doc, memberID)
	guest.insertText("guest-before ")
	waitFor(t, "the guest's edit to reach the member", func() bool { return contains(member.text(), "guest-before") })
	requestDurability(guest, "guest-request")

	authz.set(guestID, true, false)
	if err := mgr.Reauthorize(context.Background(), doc); err != nil {
		t.Fatalf("reauthorize: %v", err)
	}

	endedForbidden(t, "guest", guest)
	controls := controlMessages(guest)
	failed := slices.IndexFunc(controls, func(m model.ControlMessage) bool {
		return m.RequestID == "guest-request" && m.Kind == model.ControlPersistFailed
	})
	ended := slices.IndexFunc(controls, func(m model.ControlMessage) bool { return m.Kind == model.ControlSessionEnd })
	if failed < 0 || failed > ended {
		t.Fatalf("the outstanding durability request was not answered as failed before the session end: %+v", controls)
	}
	stillOpen(t, "member", member)

	guest.insertText("guest-after ")
	member.insertText("member-after ")
	// A newcomer's join is processed after both edits, so its state is the room's.
	witnessID := uuid.New()
	authz.set(witnessID, true, true)
	witness := joinAs(t, mgr, doc, witnessID)
	waitFor(t, "the member's edit to reach the room", func() bool { return contains(witness.text(), "member-after") })
	if contains(witness.text(), "guest-after") || contains(member.text(), "guest-after") {
		t.Fatalf("an edit the guest sent after losing write was applied: room %q, member %q", witness.text(), member.text())
	}
}

func TestReauthorizeEndsTheSessionThatLostRead(t *testing.T) {
	const doc model.DocumentID = "reauthorize-lost-read"
	authz := newActorAuthZ()
	viewerID, memberID := uuid.New(), uuid.New()
	authz.set(viewerID, true, false)
	authz.set(memberID, true, true)
	mgr := reauthorizeRoom(t, authz, fastConfig(), doc, true)

	viewer := joinAs(t, mgr, doc, viewerID)
	member := joinAs(t, mgr, doc, memberID)

	authz.set(viewerID, false, false)
	if err := mgr.Reauthorize(context.Background(), doc); err != nil {
		t.Fatalf("reauthorize: %v", err)
	}
	endedForbidden(t, "viewer", viewer)
	stillOpen(t, "member", member)
}

func TestReauthorizeKeepsSessionsWhoseAccessHolds(t *testing.T) {
	const doc model.DocumentID = "reauthorize-holds"
	authz := newActorAuthZ()
	writerID, viewerID, licensedOutID := uuid.New(), uuid.New(), uuid.New()
	authz.set(writerID, true, true)
	authz.set(viewerID, true, false)
	authz.set(licensedOutID, true, true)
	mgr := reauthorizeRoom(t, authz, fastConfig(), doc, false) // single editor

	writer := joinAs(t, mgr, doc, writerID)
	secondTab := joinAs(t, mgr, doc, writerID)
	viewer := joinAs(t, mgr, doc, viewerID)
	licensedOut := joinAs(t, mgr, doc, licensedOutID)
	if reason, readOnly := readOnlyReason(licensedOut); !readOnly || reason != model.ReasonMultiUserNotAllowed {
		t.Fatalf("second writer was not downgraded by the single-editor license: %q, %v", reason, readOnly)
	}

	before, _ := authz.counts()
	if err := mgr.Reauthorize(context.Background(), doc); err != nil {
		t.Fatalf("reauthorize: %v", err)
	}
	if calls, _ := authz.counts(); calls-before != 6 {
		t.Fatalf("reauthorize made %d evaluations for three actors, want 6 (one pair per actor)", calls-before)
	}
	for who, c := range map[string]*fakeClient{"writer": writer, "second tab": secondTab, "viewer": viewer, "licensed-out writer": licensedOut} {
		stillOpen(t, who, c)
	}
}

func TestReauthorizeEndsDecidedSessionsWhenAnotherEvaluationFails(t *testing.T) {
	const doc model.DocumentID = "reauthorize-authz-fails"
	authz := newActorAuthZ()
	actors := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	for _, a := range actors {
		authz.set(a, true, true)
	}
	mgr := reauthorizeRoom(t, authz, fastConfig(), doc, true)
	clients := make([]*fakeClient, len(actors))
	for i, a := range actors {
		clients[i] = joinAs(t, mgr, doc, a)
	}

	authz.mu.Lock()
	authz.verdicts[actors[0]] = [2]bool{true, false}
	authz.failFor = &actors[1]
	authz.delay = 50 * time.Millisecond // the others are still in flight when it fails
	authz.mu.Unlock()

	if err := mgr.Reauthorize(context.Background(), doc); err == nil {
		t.Fatal("reauthorize returned nil although an evaluation failed")
	}
	endedForbidden(t, "the actor whose own verdict lost write", clients[0])
	for i, c := range clients[1:] {
		stillOpen(t, actors[i+1].String(), c)
	}
	authz.mu.Lock()
	defer authz.mu.Unlock()
	if !authz.failed {
		t.Fatal("the scripted failure was never reached")
	}
	if authz.cancelledAfterFailure {
		t.Fatal("one failed evaluation cancelled its siblings")
	}
}

// A pass that cannot finish inside the delivery budget still ends the sessions
// whose verdicts did arrive; it does not wait for the slowest actor.
func TestReauthorizeEndsARevokedSessionWhenAnotherCheckOutlivesTheBudget(t *testing.T) {
	const doc model.DocumentID = "reauthorize-slow-core"
	authz := newActorAuthZ()
	guestID, slowID := uuid.New(), uuid.New()
	authz.set(guestID, true, true)
	authz.set(slowID, true, true)
	mgr := reauthorizeRoom(t, authz, fastConfig(), doc, true)
	guest := joinAs(t, mgr, doc, guestID)
	slow := joinAs(t, mgr, doc, slowID)

	authz.mu.Lock()
	authz.verdicts[guestID] = [2]bool{true, false}
	authz.stallFor = &slowID
	authz.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := mgr.Reauthorize(ctx, doc); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reauthorize = %v, want the delivery deadline", err)
	}
	endedForbidden(t, "guest", guest)
	stillOpen(t, "slow member", slow)
}

// gatedAuthZ holds one actor's write evaluation, after its verdict is decided,
// until released: the window between a join's authorization and its admission.
type gatedAuthZ struct {
	*actorAuthZ
	actor            uuid.UUID
	entered, release chan struct{}
}

func (g *gatedAuthZ) Evaluate(ctx context.Context, identity model.Identity, doc model.DocumentID, p model.Privilege) (model.AuthDecision, error) {
	decision, err := g.actorAuthZ.Evaluate(ctx, identity, doc, p)
	if *identity.ActorID == g.actor && p == model.PrivilegeUpdateContent {
		close(g.entered)
		<-g.release
	}
	return decision, err
}

func TestJoinWhoseGrantPredatesARevocationIsNotAdmitted(t *testing.T) {
	const doc model.DocumentID = "reauthorize-join-race"
	inner := newActorAuthZ()
	guestID, memberID := uuid.New(), uuid.New()
	inner.set(guestID, true, true)
	inner.set(memberID, true, true)
	authz := &gatedAuthZ{actorAuthZ: inner, actor: guestID, entered: make(chan struct{}), release: make(chan struct{})}
	deps := newTestDeps()
	deps.Auth, deps.AuthZ = authz, authz
	mgr := NewManager(context.Background(), deps.Deps, fastConfig(), nil, zap.NewNop())
	t.Cleanup(mgr.Close)
	multiUser := true
	if err := mgr.PreRegister(context.Background(), model.Metadata{
		ID: doc, ContentType: model.ContentTypeMemo, IsMultiUser: &multiUser,
	}); err != nil {
		t.Fatalf("pre-register: %v", err)
	}
	member := joinAs(t, mgr, doc, memberID)

	guest := newFakeClientWithIdentity(t, guestID.String())
	joined := make(chan error, 1)
	go func() {
		_, _, err := mgr.Join(context.Background(), JoinRequest{ID: doc, Content: model.ContentTypeMemo, Identity: guest.identity, Conn: guest})
		joined <- err
	}()
	<-authz.entered // the guest holds a collaborator grant and is not yet admitted

	inner.set(guestID, false, false)
	if err := mgr.Reauthorize(context.Background(), doc); err != nil {
		t.Fatalf("reauthorize: %v", err)
	}
	close(authz.release)

	if err := <-joined; !errors.Is(err, errRoomUnavailable) {
		t.Fatalf("join behind a revocation = %v, want %v", err, errRoomUnavailable)
	}
	mgr.mu.Lock()
	room := mgr.rooms[doc]
	mgr.mu.Unlock()
	var sessions []sessionGrant
	if err := roomCall(context.Background(), room, command{kind: cmdSessions, sessions: &sessions}); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(sessions) != 1 || sessions[0].actor != memberID {
		t.Fatalf("room members after the refused join = %+v, want only the member", sessions)
	}
	stillOpen(t, "member", member)
}

func TestReauthorizeWithoutALiveRoomDoesNothing(t *testing.T) {
	const doc model.DocumentID = "reauthorize-idempotent"
	authz := newActorAuthZ()
	guestID, memberID := uuid.New(), uuid.New()
	authz.set(guestID, true, true)
	authz.set(memberID, true, true)
	mgr := reauthorizeRoom(t, authz, fastConfig(), doc, true)

	if err := mgr.Reauthorize(context.Background(), "no-such-room"); err != nil {
		t.Fatalf("reauthorize without a live room: %v", err)
	}
	if calls, _ := authz.counts(); calls != 0 {
		t.Fatalf("reauthorize without a live room asked Core %d times", calls)
	}

	guest := joinAs(t, mgr, doc, guestID)
	member := joinAs(t, mgr, doc, memberID)
	authz.set(guestID, true, false)
	for range 2 {
		if err := mgr.Reauthorize(context.Background(), doc); err != nil {
			t.Fatalf("reauthorize: %v", err)
		}
	}
	endedForbidden(t, "guest", guest)
	stillOpen(t, "member", member)
	ends := 0
	for _, m := range controlMessages(guest) {
		if m.Kind == model.ControlSessionEnd {
			ends++
		}
	}
	if ends != 1 {
		t.Fatalf("the guest got %d session ends, want 1", ends)
	}
}

func TestReauthorizeFinishesAFullRoomInsideTheDeliveryBudget(t *testing.T) {
	const doc model.DocumentID = "reauthorize-full-room"
	cfg := fastConfig()
	cfg.Limits.MaxConnsPerRoom = 50
	authz := newActorAuthZ()
	mgr := reauthorizeRoom(t, authz, cfg, doc, true)
	actors := make([]uuid.UUID, cfg.Limits.MaxConnsPerRoom)
	clients := make([]*fakeClient, len(actors))
	for i := range actors {
		actors[i] = uuid.New()
		authz.set(actors[i], true, true)
		clients[i] = joinAs(t, mgr, doc, actors[i])
	}

	authz.mu.Lock()
	authz.delay = 100 * time.Millisecond
	authz.verdicts[actors[7]] = [2]bool{true, false}
	authz.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := mgr.Reauthorize(ctx, doc); err != nil {
		t.Fatalf("reauthorize a full room: %v (after %s)", err, time.Since(start))
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("reauthorize took %s, over the 5 s delivery budget", elapsed)
	}
	for i, c := range clients {
		if i == 7 {
			endedForbidden(t, "the actor that lost write", c)
			continue
		}
		stillOpen(t, actors[i].String(), c)
	}
	if _, peak := authz.counts(); peak <= 1 || peak > reauthorizeParallelism {
		t.Fatalf("peak evaluations in flight = %d, want 2..%d", peak, reauthorizeParallelism)
	}
}
