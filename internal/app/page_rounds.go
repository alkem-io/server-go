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

// PageResult is one key's page of CollectPages: the first `first` visible rows, and whether a visible row follows them.
type PageResult[R any] struct {
	Page    []R
	HasNext bool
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
	pages, err := CollectPages(ctx, first, []struct{}{{}}, func(ctx context.Context, span int, _ []struct{}) (map[struct{}]RoundRead[R], error) {
		read, err := round(ctx, span)
		return map[struct{}]RoundRead[R]{{}: read}, err
	})
	return pages[struct{}{}].Page, pages[struct{}{}].HasNext, err
}

// CollectPages is CollectPage for several lists read together, one per key: each round reads one span for every key
// still reading and returns each key's RoundRead (a key it leaves out has no candidates left), and a key stops reading
// where CollectPage would stop. Keys that each need another span therefore cost one round together, not one each.
func CollectPages[K comparable, R any](ctx context.Context, first int, keys []K, round func(ctx context.Context, span int, reading []K) (map[K]RoundRead[R], error)) (map[K]PageResult[R], error) {
	if first < 1 {
		return nil, nil
	}
	visible := make(map[K][]R, len(keys))
	for _, key := range keys {
		visible[key] = make([]R, 0, first+1)
	}
	for span, reading := first+1, keys; len(reading) > 0; span = min(span, math.MaxInt/2) * 2 {
		reads, err := round(ctx, span, reading)
		if err != nil {
			return nil, err
		}
		var next []K
		for _, key := range reading {
			read := reads[key]
			visible[key] = append(visible[key], read.Rows[:min(len(read.Rows), first+1-len(visible[key]))]...)
			if len(visible[key]) <= first && !read.Done && read.Read >= span {
				next = append(next, key)
			}
		}
		reading = next
	}
	pages := make(map[K]PageResult[R], len(keys))
	for key, rows := range visible {
		pages[key] = PageResult[R]{Page: rows[:min(first, len(rows))], HasNext: len(rows) > first}
	}
	return pages, nil
}

// SpanRead is the round half of the same rule for a list whose statement returns one row per candidate with a verdict:
// the rows of one round, in the list's order after the scan position. It counts what the round read, moves the scan
// position past every row (last is called for each, rejected ones included) and keeps the rows visible reports; it sets
// no Done, CollectPage stops on a round that read fewer rows than its span. A statement that answers a gate it denied
// with one admission-only row returns that row alone, so it counts one row, fewer than any span, and ends the list.
func SpanRead[Row, R any](rows []Row, visible func(Row) bool, row func(Row) R, last func(Row)) RoundRead[R] {
	read := RoundRead[R]{Read: len(rows)}
	for _, r := range rows {
		last(r)
		if visible(r) {
			read.Rows = append(read.Rows, row(r))
		}
	}
	return read
}
