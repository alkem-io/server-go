package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
)

var errFixtureRollback = errors.New("fixture rollback")

type heldFixtureView struct {
	*pgscope.View
	finish chan error
	done   chan error
	once   sync.Once
	result error
}

func (f *heldFixtureView) Commit(context.Context) error {
	f.once.Do(func() { f.finish <- nil; f.result = <-f.done })
	return f.result
}
func (f *heldFixtureView) Rollback(context.Context) error {
	f.once.Do(func() { f.finish <- errFixtureRollback; f.result = <-f.done })
	if errors.Is(f.result, errFixtureRollback) {
		return nil
	}
	return f.result
}
func beginFixtureView(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *heldFixtureView {
	t.Helper()
	f := &heldFixtureView{finish: make(chan error, 1), done: make(chan error, 1)}
	ready := make(chan struct{})
	source := pgscope.New(pool)
	go func() {
		callback := func(_ context.Context, view *pgscope.View) error {
			f.View = view
			close(ready)
			return <-f.finish
		}
		err := source.Write(ctx, source.TransactionBound(), callback)
		f.done <- err
	}()
	select {
	case <-ready:
	case err := <-f.done:
		require.NoError(t, err)
		t.Fatal("fixture entry did not run")
	}
	t.Cleanup(func() { require.NoError(t, f.Rollback(context.WithoutCancel(ctx))) })
	return f
}
