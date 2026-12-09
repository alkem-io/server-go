package matrixclient

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// Session is the verified Matrix session an entry middleware attaches next to the app ActorContext: the actor, its
// verified device and the device's declared authority (zero is unbound and
// fails closed there).
type Session struct {
	ActorID   uuid.UUID
	DeviceID  string
	Authority app.MessageAuthority
}

type sessionKey struct{}

func WithSession(ctx context.Context, s Session) context.Context {
	return context.WithValue(ctx, sessionKey{}, s)
}

func SessionFrom(ctx context.Context) (Session, bool) {
	s, ok := ctx.Value(sessionKey{}).(Session)
	return s, ok
}
