package app

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
)

type LoginAttemptCounter struct {
	Count            int64
	RemainingSeconds int64
}

type LoginBackoffCounters interface {
	Increment(context.Context, string, netip.Addr) (identifier, address LoginAttemptCounter, err error)
	Reset(context.Context, string, netip.Addr) error
}

type LoginBackoff struct{ Counters LoginBackoffCounters }

type LoginLockout struct {
	Reason, Message   string
	RetryAfterSeconds int64
}

func (b LoginBackoff) Check(ctx context.Context, identifier string, ip netip.Addr) (*LoginLockout, error) {
	identifier = normalizeLoginIdentifier(identifier)
	id, address, err := b.Counters.Increment(ctx, identifier, ip)
	if err != nil {
		return nil, err
	}
	identifierLocked, addressLocked := id.Count > 10, address.Count > 20
	if !identifierLocked && !addressLocked {
		return nil, nil
	}
	if addressLocked && (!identifierLocked || address.RemainingSeconds > id.RemainingSeconds) {
		minutes := (address.RemainingSeconds + 59) / 60
		return &LoginLockout{Reason: "ip", RetryAfterSeconds: address.RemainingSeconds,
			Message: fmt.Sprintf("Too many login attempts from this address. Try again in %d minutes.", minutes)}, nil
	}
	minutes := (id.RemainingSeconds + 59) / 60
	return &LoginLockout{Reason: "identifier", RetryAfterSeconds: id.RemainingSeconds,
		Message: fmt.Sprintf("Account temporarily locked due to too many failed attempts. Try again in %d minutes.", minutes)}, nil
}

func (b LoginBackoff) Reset(ctx context.Context, identifier string, ip netip.Addr) error {
	return b.Counters.Reset(ctx, normalizeLoginIdentifier(identifier), ip)
}

func normalizeLoginIdentifier(identifier string) string {
	return strings.ToLower(strings.TrimSpace(identifier))
}
