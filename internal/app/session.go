package app

import (
	"context"
	"time"
)

type SessionState uint8

const (
	SessionAbsent SessionState = iota
	SessionValid
	SessionInvalid
	SessionUnavailable
	SessionSecondFactorRequired
)

type SessionRenewal struct {
	Value     string
	ExpiresAt time.Time
}

type SessionResolution struct {
	State             SessionState
	Actor             ActorContext
	SessionID         string // Opaque Redis handle; never a credential or a log field.
	ExpiresAt         time.Time
	AbsoluteExpiresAt time.Time
	RenewAt           time.Time // when the idle renewal falls due, which an admission then performs (#22)
	Renewal           *SessionRenewal
	Err               error
}

type sessionResolutionKey struct{}

func WithSessionResolution(ctx context.Context, resolved SessionResolution) context.Context {
	return context.WithValue(ctx, sessionResolutionKey{}, resolved)
}

func SessionResolutionFrom(ctx context.Context) (SessionResolution, bool) {
	resolved, ok := ctx.Value(sessionResolutionKey{}).(SessionResolution)
	return resolved, ok
}
