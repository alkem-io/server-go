package app

import (
	"context"
	"errors"
)

// sweepPages is one keyset-paged reconciler pass: every candidate of every page is handled once, a candidate's failure never
// stops the others and is returned with them, and cancellation ends the pass. It returns how many candidates changed.
func sweepPages[K any](ctx context.Context, page func(context.Context, *K) ([]K, error), handle func(context.Context, K) (bool, error)) (int, error) {
	var cursor *K
	var failures []error
	changed := 0
	for {
		keys, err := page(ctx, cursor)
		if err != nil {
			return changed, errors.Join(append(failures, err)...)
		}
		if len(keys) == 0 {
			return changed, errors.Join(failures...)
		}
		for _, key := range keys {
			done, err := handle(ctx, key)
			if err != nil {
				failures = append(failures, err)
			} else if done {
				changed++
			}
			if ctx.Err() != nil {
				return changed, errors.Join(append(failures, ctx.Err())...)
			}
		}
		last := keys[len(keys)-1]
		cursor = &last
	}
}
