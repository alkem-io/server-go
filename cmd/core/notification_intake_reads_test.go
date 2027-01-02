package main

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type intakeStatements struct {
	mu    sync.Mutex
	names []string
}

func (s *intakeStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !postgres.IsTransactionControl(data.SQL) {
		s.mu.Lock()
		s.names = append(s.names, pgscope.StatementName(data.SQL))
		s.mu.Unlock()
	}
	return ctx
}

func (*intakeStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Chat intake reads the event, its recipients, their rules and their live registrations each as one set (DESIGN-v3
// §B, #450): a group message that mentions every member, each with a browser, runs the same statements for twelve
// members as for two, and each member gets the message's one push.
func TestChatIntakeReadsDoNotGrowWithRecipients(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	trace := &intakeStatements{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	source := pgscope.New(traced)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	worker, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	workerCtx := app.WithActor(ctx, app.ActorContext{Requester: worker, Effective: worker})
	sender, _ := convOtherActor(t, pool, "intake-sender", "Intake sender")
	senderCtx := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: sender, Effective: sender}),
		app.MessageIdentity{DeviceID: "INTAKE", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
	writer := app.NativeMessageService{Repository: store.NativeMessageWriter(matrixclient.Envelopes{IDs: matrixclient.MatrixIDs{Server: "intake.test"}})}
	intake := func(members int) []string {
		t.Helper()
		invitees := make([]uuid.UUID, members)
		for i := range invitees {
			invitees[i], _ = convOtherActor(t, pool, "intake-member-"+uuid.NewString(), "Intake member")
		}
		room := convRoom(t, pool, sender, invitees[0], false)
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT member.id,$2,'member' FROM unnest($1::uuid[]) member(id)`,
			invitees[1:], room)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
			SELECT member.id,t.id,'intake-browser-'||member.id,'active',now() FROM unnest($1::uuid[]) member(id)
			JOIN attribute_type t ON t.namespace='push' AND t.name='transport.webpush'`, invitees)
		require.NoError(t, err)
		_, err = writer.Send(senderCtx, app.SendMessageInput{RoomID: room, Body: "hello all", Mentions: &app.MessageMentions{ActorIDs: invitees},
			TransactionID: uuid.NewString()})
		require.NoError(t, err)
		var outbox int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT max(id) FROM outbox WHERE kind=$1 AND aggregate_id=$2`, kind.ChatNotificationSourceKind, room).Scan(&outbox))
		trace.mu.Lock()
		trace.names = nil
		trace.mu.Unlock()
		_, err = store.MaterializeNotification(workerCtx, outbox, "https://platform.test")
		require.NoError(t, err)
		trace.mu.Lock()
		names := trace.names
		trace.mu.Unlock()
		var pushes int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND purpose=$2`,
			outbox, kind.ChatPusherPurpose).Scan(&pushes))
		require.Equal(t, members, pushes, "each member gets the message's one push")
		return names
	}
	two := intake(2)
	require.Equal(t, two, intake(12), "twelve members and mentions take the statements two do")
	t.Logf("chat intake statements: %v", two)
}
