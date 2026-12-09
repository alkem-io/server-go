package scope

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// NativeStreamChannel is the stream-head NOTIFY raised when a native stream position is assigned
// (schema: pg_notify('native_stream', head)).
const NativeStreamChannel = "native_stream"

// listenChannels is the declared set of channels a process may LISTEN on.
var listenChannels = []string{NativeStreamChannel}

// ErrUndeclaredChannel refuses a LISTEN outside the declared set, before any connection is made.
var ErrUndeclaredChannel = errors.New("undeclared listen channel")

// ErrNilNotify refuses a Listen without a wake callback, before any connection is made.
var ErrNilNotify = errors.New("listen requires a notify callback")

// Listen holds one dedicated connection that executes nothing but LISTEN on a declared channel (and UNLISTEN at
// close): no reads, no actor, no settings. notify carries no payload, so it is a pure wake and callers re-read
// through their own bound read path. It fires once when the listen is established, covering anything missed while
// disconnected, then once per NOTIFY, and returns the first error; reconnecting, with its backoff, is the caller's.
// A process runs one listener per channel and fans it out, never one connection per waiter.
func (s *Source) Listen(ctx context.Context, channel string, notify func()) error {
	if !slices.Contains(listenChannels, channel) {
		return fmt.Errorf("%w: %q", ErrUndeclaredChannel, channel)
	}
	if notify == nil {
		return ErrNilNotify
	}
	if err := checkAcquisition(ctx, "listen"); err != nil {
		return err
	}
	connection, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	identifier := pgx.Identifier{channel}.Sanitize()
	defer func(ctx context.Context) {
		closeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.bound)
		defer cancel()
		_, _ = connection.Exec(closeContext, "UNLISTEN "+identifier)
		_ = connection.Close(closeContext)
	}(ctx)
	if _, err := connection.Exec(ctx, "LISTEN "+identifier); err != nil {
		return err
	}
	notify()
	for {
		if _, err := connection.WaitForNotification(ctx); err != nil {
			return err
		}
		notify()
	}
}
