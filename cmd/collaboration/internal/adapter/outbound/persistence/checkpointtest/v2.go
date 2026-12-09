package checkpointtest

import (
	"bytes"
	"context"
	"testing"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"
	"github.com/antst/go-yjs/crdt"
	"github.com/stretchr/testify/require"
)

// V2 exercises the raw Yjs checkpoint contract shared by the File and memory stores.
func V2(t *testing.T, store persistence.CheckpointStore) {
	t.Helper()
	ctx := t.Context()
	require.Equal(t, persistence.Unfenced, store.FenceMode())

	first := checkpoint(t, "doc", "first", persistence.EncodingV2)
	_, err := store.LoadCheckpoint(ctx, first.DocumentID)
	require.ErrorIs(t, err, persistence.ErrNotFound)

	unspecified := first
	unspecified.Encoding = persistence.EncodingUnspecified
	_, err = store.SaveCheckpoint(ctx, unspecified)
	require.ErrorIs(t, err, persistence.ErrEncodingRequired)
	v1 := checkpoint(t, first.DocumentID, "V1 state", persistence.EncodingV1)
	_, err = store.SaveCheckpoint(ctx, v1)
	require.ErrorIs(t, err, persistence.ErrUnsupportedEncoding)
	fenced := first
	fenced.Fence = 1
	_, err = store.SaveCheckpoint(ctx, fenced)
	require.ErrorIs(t, err, persistence.ErrUnexpectedFence)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.SaveCheckpoint(cancelled, first)
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.LoadCheckpoint(ctx, first.DocumentID)
	require.ErrorIs(t, err, persistence.ErrNotFound)

	borrowed := first
	borrowed.Update = bytes.Clone(first.Update)
	borrowed.StateVector = bytes.Clone(first.StateVector)
	revision, err := store.SaveCheckpoint(ctx, borrowed)
	require.NoError(t, err)
	require.NotZero(t, revision)
	borrowed.Update[0] ^= 0xff
	borrowed.StateVector[0] ^= 0xff

	got := load(t, store, first)
	require.Equal(t, revision, got.Revision)
	got.Update[0] ^= 0xff
	got.StateVector[0] ^= 0xff
	require.Equal(t, revision, load(t, store, first).Revision)

	other := checkpoint(t, "other", "separate document", persistence.EncodingV2)
	_, err = store.SaveCheckpoint(ctx, other)
	require.NoError(t, err)
	load(t, store, first)
	next := checkpoint(t, first.DocumentID, "replacement state", persistence.EncodingV2)
	nextRevision, err := store.SaveCheckpoint(ctx, next)
	require.NoError(t, err)
	require.Greater(t, nextRevision, revision)
	require.Equal(t, nextRevision, load(t, store, next).Revision)
	load(t, store, other)

	_, err = store.LoadCheckpoint(cancelled, first.DocumentID)
	require.ErrorIs(t, err, context.Canceled)
}

func checkpoint(t *testing.T, id backend.DocumentID, text string, encoding persistence.CheckpointEncoding) persistence.SaveCheckpointRequest {
	t.Helper()
	doc := crdt.NewDoc("checkpoint", crdt.WithClientID(1))
	defer doc.Destroy()
	doc.GetText("body").Insert(0, text, crdt.Object{})
	encode := crdt.EncodeStateAsUpdateV2
	if encoding == persistence.EncodingV1 {
		encode = crdt.EncodeStateAsUpdate
	}
	update, err := encode(doc, nil)
	require.NoError(t, err)
	return persistence.SaveCheckpointRequest{DocumentID: id, Encoding: encoding, Update: update, StateVector: crdt.EncodeStateVector(doc)}
}

func load(t *testing.T, store persistence.CheckpointStore, want persistence.SaveCheckpointRequest) persistence.Checkpoint {
	t.Helper()
	got, err := store.LoadCheckpoint(t.Context(), want.DocumentID)
	require.NoError(t, err)
	require.Equal(t, want.Update, got.Update)
	require.Equal(t, want.StateVector, got.StateVector)
	require.Equal(t, want.Encoding, got.Encoding)
	return got
}
