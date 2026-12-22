package app

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type typingPolicyRepo struct {
	policy   NativeTypingPolicy
	err      error
	actor    uuid.UUID
	room     uuid.UUID
	identity MessageIdentity
	calls    int
}

func (r *typingPolicyRepo) TypingPolicy(ctx context.Context, room uuid.UUID) (NativeTypingPolicy, error) {
	r.actor, r.room = ActorFrom(ctx).Effective, room
	r.identity, _ = MessageIdentityFrom(ctx)
	r.calls++
	return r.policy, r.err
}

type typingWriter struct {
	sets      int
	starts    int // sets that announced the actor's typing
	clears    int
	room      uuid.UUID
	actor     uuid.UUID
	device    string
	until     time.Time
	stored    time.Time // the expiry the store holds for the request's device, read by Expiries
	err       error
	expiryErr error
}

func (w *typingWriter) Set(_ context.Context, room, actor uuid.UUID, device string, until time.Time, announce bool) error {
	w.sets++
	if announce {
		w.starts++
	}
	w.room, w.actor, w.device, w.until, w.stored = room, actor, device, until, until
	return w.err
}

func (w *typingWriter) Clear(_ context.Context, room, actor uuid.UUID, device string, _ bool) error {
	w.clears++
	w.room, w.actor, w.device, w.stored = room, actor, device, time.Time{}
	return w.err
}

func (w *typingWriter) Expiries(context.Context, uuid.UUID, uuid.UUID) (map[string]time.Time, error) {
	return map[string]time.Time{typingDevice: w.stored}, w.expiryErr
}

// typingDevice is the device of the fixture's verified Matrix session.
const typingDevice = "verified"

func typingFixture() (*NativeTypingService, *typingPolicyRepo, *typingWriter, context.Context) {
	r := &typingPolicyRepo{policy: NativeTypingPolicy{Allowed: true, TimeoutDefault: 30 * time.Second, TimeoutMax: 120 * time.Second}}
	w := &typingWriter{}
	s := &NativeTypingService{Repository: r, Store: w}
	ctx := WithActor(context.Background(), ActorContext{Requester: uuid.New(), Effective: uuid.New()})
	ctx = WithMessageIdentity(ctx, MessageIdentity{Authority: MessageAuthorityBearer, DeviceID: typingDevice, Transport: MessageTransportMatrix, GrantRef: &DeviceGrantRef{ClientID: "element", ConsentRequestID: uuid.New()}})
	return s, r, w, ctx
}

func TestNativeTypingClampsToTheDeclaredTimeoutAndClears(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout *int64
		want    time.Duration
	}{
		{"absent uses the declaration", nil, 30 * time.Second},
		{"shorter request", int64Pointer(5000), 5 * time.Second},
		{"below maximum", int64Pointer(60000), 60 * time.Second},
		{"above maximum", int64Pointer(300000), 120 * time.Second},
		{"overflowing duration", int64Pointer(math.MaxInt64), 120 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, writer, ctx := typingFixture()
			room := uuid.New()
			before := time.Now()
			require.NoError(t, s.SetTyping(ctx, SetTypingInput{RoomID: room, Typing: true, TimeoutMillis: tc.timeout}))
			after := time.Now()
			assert.Equal(t, 1, writer.sets)
			assert.Equal(t, ActorFrom(ctx).Effective, writer.actor)
			assert.Equal(t, room, writer.room)
			assert.Equal(t, typingDevice, writer.device, "typing is kept for the session's device")
			assert.Equal(t, writer.actor, repo.actor)
			assert.Equal(t, room, repo.room)
			identity, _ := MessageIdentityFrom(ctx)
			assert.Equal(t, identity, repo.identity, "the snapshot receives the original Matrix identity")
			assert.Equal(t, 1, repo.calls, "one policy snapshot admits a typing request")
			assert.False(t, writer.until.Before(before.Add(tc.want)))
			assert.False(t, writer.until.After(after.Add(tc.want)))
			require.NoError(t, s.SetTyping(ctx, SetTypingInput{RoomID: room, Typing: false}))
			assert.Equal(t, 1, writer.clears)
			assert.Equal(t, 1, writer.sets, "clearing never writes a second expiry")
			assert.Equal(t, 2, repo.calls)
		})
	}
}

// A request that leaves the typists as they are is answered from the store before the policy read and writes
// nothing: a stop by an actor who is not typing, and a start while the stored entry lasts half the requested timeout.
func TestNativeTypingNoOpsReadOnlyTheStore(t *testing.T) {
	s, repo, writer, ctx := typingFixture()
	room := uuid.New()
	set := func(typing bool, timeout *int64) {
		t.Helper()
		require.NoError(t, s.SetTyping(ctx, SetTypingInput{RoomID: room, Typing: typing, TimeoutMillis: timeout}))
	}
	set(false, nil)
	assert.Zero(t, repo.calls, "a stop by an actor who is not typing reads no policy")
	assert.Zero(t, writer.clears)
	set(true, int64Pointer(30000))
	assert.Equal(t, 1, repo.calls, "a start reads the policy")
	assert.Equal(t, 1, writer.starts, "and is written as a start")
	set(true, int64Pointer(30000))
	set(true, nil)
	assert.Equal(t, 1, repo.calls, "a renewal within half the timeout reads no policy")
	assert.Equal(t, 1, writer.sets, "and writes nothing")
	writer.stored = time.Now().Add(14 * time.Second)
	set(true, int64Pointer(30000))
	assert.Equal(t, 2, repo.calls, "an expiry moving by more than half the timeout is checked and written")
	assert.Equal(t, 2, writer.sets)
	assert.Equal(t, 1, writer.starts, "as a renewal, not a start")
	writer.stored = time.Now().Add(-time.Millisecond)
	set(false, nil)
	assert.Equal(t, 2, repo.calls, "a stop after the entry expired reads no policy")
	set(true, nil)
	set(false, nil)
	assert.Equal(t, 4, repo.calls, "a start after expiry and a stop while typing read the policy")
	assert.Equal(t, 3, writer.sets)
	assert.Equal(t, 2, writer.starts, "a start after expiry is a start")
	assert.Equal(t, 1, writer.clears)
	writer.stored = time.Now().Add(500 * time.Microsecond) // under a millisecond either way: none of it left
	set(true, int64Pointer(1))
	assert.Equal(t, 3, writer.starts, "even a one-millisecond start is written once nothing of the entry is left")

	writer.expiryErr = errors.New("redis unavailable")
	assert.Error(t, s.SetTyping(ctx, SetTypingInput{RoomID: room, Typing: true}))
	assert.Equal(t, 5, repo.calls, "a failed store read fails the request before the policy read")
}

func TestNativeTypingDenialsDoNotReachTheEphemeralStore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*NativeTypingService, *typingPolicyRepo)
	}{
		{"verdict denied", func(_ *NativeTypingService, r *typingPolicyRepo) { r.policy.Allowed = false }},
		{"policy failure", func(_ *NativeTypingService, r *typingPolicyRepo) {
			r.err = errors.New("SQL unavailable")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, w, ctx := typingFixture()
			tc.change(s, r)
			assert.Error(t, s.SetTyping(ctx, SetTypingInput{RoomID: uuid.New(), Typing: true}))
			assert.Zero(t, w.sets)
			assert.Zero(t, w.clears)
		})
	}
	s, _, w, ctx := typingFixture()
	for _, bad := range []context.Context{
		context.Background(),
		WithActor(ctx, ActorContext{Anonymous: true}),
		WithMessageIdentity(ctx, MessageIdentity{Authority: MessageAuthorityBearer, Transport: MessageTransportServer}),
		WithMessageIdentity(ctx, MessageIdentity{Authority: MessageAuthorityBearer, Transport: MessageTransportMatrix}),
		WithMessageIdentity(ctx, MessageIdentity{Authority: MessageAuthorityBearer, Transport: MessageTransportMatrix, DeviceID: "verified"}),
		WithMessageIdentity(ctx, MessageIdentity{Authority: MessageAuthorityBearer, Transport: MessageTransportMatrix, DeviceID: "verified", GrantRef: &DeviceGrantRef{ClientID: "element"}}),
		WithMessageIdentity(ctx, MessageIdentity{Authority: MessageAuthorityBearer, Transport: MessageTransportMatrix, DeviceID: "verified", GrantRef: &DeviceGrantRef{ConsentRequestID: uuid.New()}}),
	} {
		assert.ErrorIs(t, s.SetTyping(bad, SetTypingInput{RoomID: uuid.New(), Typing: true}), domain.ErrForbidden)
	}
	for _, input := range []SetTypingInput{
		{}, {RoomID: uuid.New(), Typing: true, TimeoutMillis: int64Pointer(0)},
		{RoomID: uuid.New(), Typing: false, TimeoutMillis: int64Pointer(-1)},
	} {
		assert.ErrorIs(t, s.SetTyping(ctx, input), domain.ErrInvalid)
	}
	assert.Zero(t, w.sets)
	assert.Zero(t, w.clears)
}

func TestNativeTypingStoreFailuresPropagate(t *testing.T) {
	s, _, w, ctx := typingFixture()
	w.err = errors.New("Redis unavailable")
	for _, typing := range []bool{true, false} {
		assert.ErrorIs(t, s.SetTyping(ctx, SetTypingInput{RoomID: uuid.New(), Typing: typing}), w.err)
	}
}

func TestNativeTypingPreservesThePlatformSessionAuthorityWithoutAGrant(t *testing.T) {
	s, repo, writer, ctx := typingFixture()
	identity := MessageIdentity{Authority: MessageAuthorityPlatformSession, DeviceID: "server-derived-device", Transport: MessageTransportMatrix}
	ctx = WithMessageIdentity(ctx, identity)
	require.NoError(t, s.SetTyping(ctx, SetTypingInput{RoomID: uuid.New(), Typing: true}))
	assert.Equal(t, identity, repo.identity)
	assert.Equal(t, 1, repo.calls)
	assert.Equal(t, 1, writer.sets)
	assert.Zero(t, writer.clears)
}

func TestNativeTypingStartupRequiresThePolicyAndStore(t *testing.T) {
	s, repo, store, _ := typingFixture()
	require.NoError(t, s.Validate())
	for _, incomplete := range []*NativeTypingService{nil, {Store: store}, {Repository: repo}} {
		require.ErrorIs(t, incomplete.Validate(), domain.ErrKindUnbound)
	}
}

func int64Pointer(n int64) *int64 { return &n }
