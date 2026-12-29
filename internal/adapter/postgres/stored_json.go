package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/domain"
)

// rewriteStoredJSON writes stored JSON objects whose new values Go computes (S27-NO-JSON-IN-DB), each over exactly the value
// it read. read returns the rows to edit in a stable order, a stored NULL as nil (missed is nil on the first round); edit
// changes one row's object and reports whether it changed; write stores the changed rows and returns the keys it wrote.
// Not a lock: a row that a concurrent writer committed between the read and the write matches no row in the write under
// READ COMMITTED, so it is read and edited again, and a row gone from the read is left. A row only comes round again after
// another writer committed a change to it, so there is no cap (S15); a missed row that reads back unchanged fails instead.
func rewriteStoredJSON[K comparable](ctx context.Context, read func(ctx context.Context, missed []K) ([]K, [][]byte, error),
	edit func(K, map[string]json.RawMessage) (bool, error), write func(ctx context.Context, keys []K, observed, next [][]byte) ([]K, error),
) ([]K, error) {
	var written, missed []K
	var previous map[K][]byte
	for first := true; first || len(missed) > 0; first = false {
		found, values, err := read(ctx, missed)
		if err != nil {
			return nil, err
		}
		keys, observed, next, err := editStoredJSON(found, values, previous, edit)
		if err != nil {
			return nil, err
		}
		if len(keys) == 0 {
			break
		}
		done, err := write(ctx, keys, observed, next)
		if err != nil {
			return nil, err
		}
		written = append(written, done...)
		wrote := make(map[K]bool, len(done))
		for _, key := range done {
			wrote[key] = true
		}
		missed, previous = nil, make(map[K][]byte)
		for i, key := range keys {
			if !wrote[key] {
				missed, previous[key] = append(missed, key), observed[i]
			}
		}
	}
	return written, nil
}

// editStoredJSON edits each row read and returns the changed ones with the values they were read at; a row the last write
// missed that reads back unchanged fails.
func editStoredJSON[K comparable](found []K, values [][]byte, previous map[K][]byte, edit func(K, map[string]json.RawMessage) (bool, error),
) (keys []K, observed, next [][]byte, err error) {
	for i, key := range found {
		if old, again := previous[key]; again && bytes.Equal(old, values[i]) {
			return nil, nil, nil, fmt.Errorf("stored JSON write matched no row of an unchanged value: %w", domain.ErrConflict)
		}
		object := map[string]json.RawMessage{}
		if values[i] != nil {
			if err := json.Unmarshal(values[i], &object); err != nil {
				return nil, nil, nil, err
			}
		}
		changed, err := edit(key, object)
		if err != nil {
			return nil, nil, nil, err
		}
		if !changed {
			continue
		}
		value, err := json.Marshal(object)
		if err != nil {
			return nil, nil, nil, err
		}
		keys, observed, next = append(keys, key), append(observed, values[i]), append(next, value)
	}
	return keys, observed, next, nil
}

// rewriteStoredJSONRow is rewriteStoredJSON over one row, which read reports absent with pgx.ErrNoRows and write reports
// written by its row count.
func rewriteStoredJSONRow(ctx context.Context, read func(context.Context) ([]byte, error), edit func(map[string]json.RawMessage) (bool, error),
	write func(ctx context.Context, observed, next []byte) (int64, error),
) (bool, error) {
	written, err := rewriteStoredJSON(ctx, func(ctx context.Context, _ []struct{}) ([]struct{}, [][]byte, error) {
		value, err := read(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil
		}
		return []struct{}{{}}, [][]byte{value}, err
	}, func(_ struct{}, object map[string]json.RawMessage) (bool, error) {
		return edit(object)
	}, func(ctx context.Context, keys []struct{}, observed, next [][]byte) ([]struct{}, error) {
		n, err := write(ctx, observed[0], next[0])
		if n == 0 {
			return nil, err
		}
		return keys, err
	})
	return len(written) > 0, err
}
