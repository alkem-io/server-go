package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestNativeMessageWriterUsesVerifiedBearerAndConversationAdmission(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	renderer := matrixclient.Envelopes{IDs: matrixclient.MatrixIDs{Server: "example.test"}}
	writer := app.NativeMessageService{Repository: f.store.NativeMessageWriter(renderer)}
	input := app.SendMessageInput{RoomID: f.room, Body: "inherited room send", TransactionID: "inherited-room"}
	member := f.context(t.Context())
	_, err := writer.Send(member, input)
	require.ErrorIs(t, err, domain.ErrForbidden, "this writer serves conversations under messaging")
	var admin uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent.created_by FROM entity room
 JOIN entity parent ON parent.id=room.parent_id WHERE room.id=$1`, f.room).Scan(&admin))
	f = f.withBearer(t, admin)
	ctx := f.context(t.Context())
	peer, _, _ := creationTestActors(t, f.pool)
	conversations := app.ConversationService{Rooms: f.store}
	room, err := conversations.CreateConversation(ctx, app.CreateConversationInput{Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	f.room, input.RoomID = room, room
	result, err := writer.Send(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, result.RecordID)
	var sender uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT sender_id FROM message WHERE id=$1 AND scope_id=$2`, result.RecordID, f.room).Scan(&sender))
	require.Equal(t, admin, sender)

	identity, ok := app.MessageIdentityFrom(ctx)
	require.True(t, ok)
	wrongFamily := *identity.GrantRef
	wrongFamily.ConsentRequestID = uuid.New()
	identity.GrantRef = &wrongFamily
	input.TransactionID = "wrong-device-family"
	_, err = writer.Send(app.WithMessageIdentity(ctx, identity), input)
	require.ErrorIs(t, err, domain.ErrForbidden)
	var refused *pgconn.PgError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "AKX06", refused.Code, "the mismatched family is refused at the SQL device binding")
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1`, f.room).Scan(&count))
	require.Equal(t, 1, count)

	bare, err := writer.Send(ctx, app.SendMessageInput{
		RoomID: f.room, Body: "bare", ThreadRoot: result.RecordID, TransactionID: "bare-thread",
	})
	require.NoError(t, err)
	thread := app.SendMessageInput{
		RoomID: f.room, Body: "explicit reply", ThreadRoot: result.RecordID, ReplyTo: bare.RecordID,
		FallingBack: new(false), TransactionID: "rich-thread",
	}
	written, err := writer.Send(ctx, thread)
	require.NoError(t, err)
	var target, root uuid.UUID
	var fallback *bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT reply_root_id,relation_id,(payload->>'is_falling_back')::boolean
 FROM message WHERE id=$1`, written.RecordID).Scan(&root, &target, &fallback))
	require.Equal(t, *result.RecordID, root)
	require.Equal(t, *bare.RecordID, target)
	require.Equal(t, new(false), fallback)
	thread.FallingBack = nil
	_, err = writer.Send(ctx, thread)
	require.ErrorIs(t, err, domain.ErrConflict)

	annotation := app.AddReactionInput{RoomID: f.room, MessageID: *written.RecordID, Key: "❤️‍🔥", TransactionID: "reaction"}
	reacted, err := writer.AddReaction(ctx, annotation)
	require.NoError(t, err)
	replay, err := writer.AddReaction(ctx, annotation)
	require.NoError(t, err)
	require.Equal(t, reacted.RecordID, replay.RecordID)
	var key string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT relation_id,payload->>'key' FROM message WHERE id=$1`, reacted.RecordID).Scan(&target, &key))
	require.Equal(t, *written.RecordID, target)
	require.Equal(t, annotation.Key, key)
	annotation.Key = "👍"
	_, err = writer.AddReaction(ctx, annotation)
	require.ErrorIs(t, err, domain.ErrConflict)

	remove := app.RedactMessageInput{RoomID: f.room, MessageID: *reacted.RecordID, TransactionID: "reaction-redaction"}
	_, err = writer.Redact(member, remove)
	require.ErrorIs(t, err, domain.ErrForbidden)
	redacted, err := writer.Redact(ctx, remove)
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT relation_id FROM message WHERE id=$1`, redacted.RecordID).Scan(&target))
	require.Equal(t, *reacted.RecordID, target)
	removeText := app.RedactMessageInput{RoomID: f.room, MessageID: *written.RecordID, TransactionID: "text-redaction"}
	_, err = writer.Redact(member, removeText)
	require.ErrorIs(t, err, domain.ErrForbidden)
	textRedaction, err := writer.Redact(ctx, removeText)
	require.NoError(t, err)
	require.NotNil(t, textRedaction.RecordID)
	var scrubbed bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT NOT (payload ? 'body') FROM message WHERE id=$1`, written.RecordID).Scan(&scrubbed))
	require.True(t, scrubbed)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE id IN ($1,$2)`, reacted.RecordID, redacted.RecordID).Scan(&count))
	require.Zero(t, count, "the redacted reply takes its reaction and that reaction's redaction")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT message_count FROM room WHERE id=$1`, f.room).Scan(&count))
	require.Equal(t, 2, count, "redacted content and reactions do not count toward the room summary")
}

func TestNativeDeviceAssertionIsReadOnlyAndLockFree(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	for _, isolation := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead} {
		t.Run(string(isolation), func(t *testing.T) {
			err := f.store.WithReadTransactionOptions(f.context(t.Context()), pgx.TxOptions{IsoLevel: isolation}, func(ctx context.Context, scoped *BoundStore) error {
				_, err := scoped.db.Exec(ctx, `SET LOCAL track_functions='all'`)
				require.NoError(t, err)
				var before, calls int64
				require.NoError(t, scoped.db.QueryRow(ctx, `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions WHERE funcname='message_assert_device_binding'`).Scan(&before))
				require.NoError(t, scoped.SetMessageIdentity(ctx))
				require.NoError(t, scoped.db.QueryRow(ctx, `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions WHERE funcname='message_assert_device_binding'`).Scan(&calls))
				require.Equal(t, before, calls, "context binding must not assert a family")
				require.NoError(t, scoped.AssertDeviceBinding(ctx, nil))
				require.NoError(t, scoped.db.QueryRow(ctx, `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions WHERE funcname='message_assert_device_binding'`).Scan(&calls))
				require.Equal(t, before+1, calls)
				var assigned, advisory bool
				var readOnly, actualIsolation string
				require.NoError(t, scoped.db.QueryRow(ctx, `SELECT pg_current_xact_id_if_assigned() IS NOT NULL,
 EXISTS(SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='advisory'),
 current_setting('transaction_read_only'),current_setting('transaction_isolation')`).Scan(&assigned, &advisory, &readOnly, &actualIsolation))
				require.False(t, assigned)
				require.False(t, advisory)
				require.Equal(t, "on", readOnly)
				require.Equal(t, string(isolation), actualIsolation)
				return nil
			})
			require.NoError(t, err)
		})
	}
}

func TestNativeDeviceAssertionRefusesBeforeBinding(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	base := f.context(t.Context())
	for _, authority := range []app.MessageAuthority{app.MessageAuthorityBearer, app.MessageAuthorityPlatformSession} {
		identity, ok := app.MessageIdentityFrom(base)
		require.True(t, ok)
		identity.Authority = authority
		if authority == app.MessageAuthorityPlatformSession {
			identity.GrantRef = nil
		}
		ctx := app.WithMessageIdentity(base, identity)
		require.NoError(t, f.store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
			requireMessageBindingInvariant(t, bound.AssertDeviceBinding(ctx, nil))
			require.NoError(t, bound.SetMessageIdentity(ctx))
			require.NoError(t, bound.AssertDeviceBinding(ctx, nil))
			return nil
		}))
	}
}

func TestNativeDeviceAssertionCannotSwitchBoundIdentity(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	base := f.context(t.Context())
	identity, ok := app.MessageIdentityFrom(base)
	require.True(t, ok)
	secondRef := app.DeviceGrantRef{ClientID: "second-client", ConsentRequestID: uuid.New()}
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT $1,$1,id,'second-device',jsonb_build_object('requester',$1::uuid,'provider_subject',$2::uuid,
 'consent_request_id',$3::uuid,'client_id',$4::text,'state','live','bound_at',now())
 FROM attribute_type WHERE namespace='core' AND name='matrix_device'`, f.actor, uuid.New(), secondRef.ConsentRequestID, secondRef.ClientID)
	require.NoError(t, err)
	for _, test := range []struct {
		name string
		want error
	}{
		{"live-device", domain.ErrForbidden},
		{"client", domain.ErrForbidden},
		{"family", domain.ErrForbidden},
		{"transport", domain.ErrForbidden},
		{"requester", app.ErrActorUnbound},
		{"effective", app.ErrActorUnbound},
		{"authority", domain.ErrForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := identity
			ref := f.grantRef
			changed.GrantRef = &ref
			actor := app.ActorFrom(base)
			switch test.name {
			case "live-device":
				changed.DeviceID, changed.GrantRef = "second-device", &secondRef
			case "client":
				ref.ClientID = secondRef.ClientID
			case "family":
				ref.ConsentRequestID = secondRef.ConsentRequestID
			case "transport":
				changed = app.MessageIdentity{Transport: app.MessageTransportServer, ServiceActorID: actor.Requester}
			case "requester":
				actor.Requester = uuid.New()
			case "effective":
				actor.Effective = uuid.New()
			case "authority":
				changed.Authority, changed.GrantRef = app.MessageAuthorityPlatformSession, nil
			}
			require.NoError(t, f.store.WithReadTransaction(base, func(ctx context.Context, bound *BoundStore) error {
				require.NoError(t, bound.SetMessageIdentity(ctx))
				changedCtx := app.WithMessageIdentity(app.WithActor(ctx, actor), changed)
				if errors.Is(test.want, app.ErrActorUnbound) {
					requireMessageBindingInvariant(t, bound.SetMessageIdentity(changedCtx))
				} else {
					require.ErrorIs(t, bound.SetMessageIdentity(changedCtx), test.want)
				}
				requireMessageBindingInvariant(t, bound.AssertDeviceBinding(changedCtx, nil))
				require.NoError(t, bound.AssertDeviceBinding(ctx, nil), "a refused rebind must leave the complete original binding intact")
				return nil
			}))
		})
	}
	second := identity
	second.DeviceID, second.GrantRef = "second-device", &secondRef
	ctx := app.WithMessageIdentity(base, second)
	require.NoError(t, f.store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		require.NoError(t, bound.SetMessageIdentity(ctx))
		return bound.AssertDeviceBinding(ctx, nil)
	}))
}

func TestNativePlatformBindingCannotAcquireABearerFamily(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	base := f.context(t.Context())
	identity, ok := app.MessageIdentityFrom(base)
	require.True(t, ok)
	identity.Authority, identity.GrantRef = app.MessageAuthorityPlatformSession, nil
	ctx := app.WithMessageIdentity(base, identity)
	require.NoError(t, f.store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		require.NoError(t, bound.SetMessageIdentity(ctx))
		bearer, _ := app.MessageIdentityFrom(base)
		changed := app.WithMessageIdentity(ctx, bearer)
		require.ErrorIs(t, bound.SetMessageIdentity(changed), domain.ErrForbidden)
		requireMessageBindingInvariant(t, bound.AssertDeviceBinding(changed, nil))
		require.NoError(t, bound.AssertDeviceBinding(ctx, nil))
		return nil
	}))
}

func requireMessageBindingInvariant(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.False(t, errors.Is(err, domain.ErrForbidden), "an internal binding mismatch must not become a permission verdict")
	require.False(t, errors.Is(err, domain.ErrInvalid), "an internal binding mismatch must not become client input failure")
}

func TestNativeMessageBindingDoesNotAcceptCancelledQueries(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	require.NoError(t, f.store.WithReadTransaction(f.context(t.Context()), func(ctx context.Context, bound *BoundStore) error {
		require.NoError(t, bound.SetMessageIdentity(ctx))
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		require.ErrorIs(t, bound.SetMessageIdentity(cancelled), context.Canceled)
		require.ErrorIs(t, bound.AssertDeviceBinding(cancelled, nil), context.Canceled)
		return nil
	}))
}

func TestNativeDeviceAssertionRequiresTheBoundActorContext(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	require.NoError(t, f.store.WithReadTransaction(f.context(t.Context()), func(ctx context.Context, bound *BoundStore) error {
		require.NoError(t, bound.SetMessageIdentity(ctx))
		for _, actor := range []app.ActorContext{{}, {Anonymous: true}} {
			requireMessageBindingInvariant(t, bound.AssertDeviceBinding(app.WithActor(ctx, actor), nil))
		}
		require.NoError(t, bound.AssertDeviceBinding(ctx, nil))
		return nil
	}))
}
