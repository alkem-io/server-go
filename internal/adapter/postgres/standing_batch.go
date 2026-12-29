package postgres

import (
	"context"
	"sync"

	"github.com/alkem-io/server-go/internal/app"
)

// standingKey carries the standing batch of the outermost read scope.
type standingKey struct{}

// standingBatch is the documents a read scope loaded whose selections ask the viewer's standing. The scope reads the standing of
// all their space faces once, in its own snapshot, when it ends: every face the document holds is there by then, whichever
// entry point loaded it and in however many rounds, so no entry point reads the standing or can skip it.
type standingBatch struct {
	mu        sync.Mutex
	documents []standingDocument
}

// withStandingBatch runs read in the outermost read scope's batch and, when it is the outermost, resolves the batch after it.
func withStandingBatch(ctx context.Context, bound *BoundStore, read func(context.Context) error) error {
	if ctx.Value(standingKey{}) != nil {
		return read(ctx)
	}
	batch := &standingBatch{}
	if err := read(context.WithValue(ctx, standingKey{}, batch)); err != nil {
		return err
	}
	batch.mu.Lock()
	defer batch.mu.Unlock()
	return readJoinFlags(ctx, bound, batch.documents)
}

// registerStanding adds a loaded document to its read scope's batch when its selection asks the viewer's standing.
func registerStanding(ctx context.Context, headers app.BootDocument, selection app.SpaceSelection) {
	if batch, ok := ctx.Value(standingKey{}).(*standingBatch); ok && selection.AsksStanding() {
		batch.mu.Lock()
		defer batch.mu.Unlock()
		batch.documents = append(batch.documents, standingDocument{headers: headers, selection: selection})
	}
}
