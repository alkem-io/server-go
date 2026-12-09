package app

import "context"

// RunAbandonable is file-replication-service e1f7f37 domain.RunAbandonable (parity-replication B4): fn runs in its own
// goroutine and its result is returned, but ctx is honoured even when fn cannot (a filesystem call blocked in a hung fsync or
// write on a wedged mount, which Go cannot interrupt): on cancellation it returns onCancel() and abandons the goroutine, one
// per wedged operation, so the worker is freed. The result channel is buffered so the abandoned goroutine never blocks on its
// send, and a panic in fn is recovered there and mapped by onPanic. fn and onCancel receive ctx, never capture it.
func RunAbandonable[T any](ctx context.Context, fn func(context.Context) T, onCancel func(context.Context) T, onPanic func(recovered any) T) T {
	ch := make(chan T, 1)
	go func(ctx context.Context) {
		defer func() {
			if r := recover(); r != nil {
				ch <- onPanic(r)
			}
		}()
		ch <- fn(ctx)
	}(ctx)
	select {
	case <-ctx.Done():
		return onCancel(ctx)
	case res := <-ch:
		return res
	}
}
