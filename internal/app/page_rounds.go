package app

import (
	"context"
	"math"
)

// RoundRead is what one round of a list read returns. Rows are only the rows the caller may see, in the list's order,
// after the scan position the round itself keeps; Read is how many candidates the round took from the source (the
// admitted rows and the rejected ones), Done says the candidates have ended.
type RoundRead[R any] struct {
	Rows []R
	Read int
	Done bool
}

// CollectPage is the one rule every round-based list follows (alkem-io/server-go#237): rounds read a span of
// candidates, the first span is first+1 and each next one twice the last, until first+1 visible rows are found or the
// candidates end. The page is the first `first` visible rows and hasNext says a visible row follows them.
//
// The scan position lives inside round and never leaves it: a caller builds the public cursor from the last row of the
// returned page and from nothing else, so a cursor never names a row that was rejected, hidden or not served, and a
// tail of rejected rows ends the list instead of giving a next page. Reading resumes after the served row, so rejected
// rows between pages are read again, never skipped.
func CollectPage[R any](ctx context.Context, first int, round func(ctx context.Context, span int) (RoundRead[R], error)) (page []R, hasNext bool, err error) {
	if first < 1 {
		return nil, false, nil
	}
	visible := make([]R, 0, first+1)
	for span := first + 1; ; span = min(span, math.MaxInt/2) * 2 {
		read, err := round(ctx, span)
		if err != nil {
			return nil, false, err
		}
		visible = append(visible, read.Rows...)
		if len(visible) > first || read.Done || read.Read < span {
			break
		}
	}
	return visible[:min(first, len(visible))], len(visible) > first, nil
}
