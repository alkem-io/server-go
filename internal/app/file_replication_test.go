package app_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
)

// ledger is the replication repository's contract in memory: candidates, one claimed work per candidate, and the outcome.
type ledger struct {
	mu        sync.Mutex
	works     map[app.ReplicaCandidate]app.BlobReplication
	claimed   []app.ReplicaCandidate
	failed    []app.ReplicaCandidate
	present   []app.ReplicaCandidate
	repaired  int64
	states    []app.ReplicaTargetState
	repairErr error
	panicOn   string
}

func (l *ledger) ReplicaCandidates(context.Context, app.ReplicaSelection) ([]app.ReplicaCandidate, error) {
	candidates := make([]app.ReplicaCandidate, 0, len(l.works))
	for candidate := range l.works {
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

func (l *ledger) ReplicateBlob(ctx context.Context, candidate app.ReplicaCandidate, process func(context.Context, app.BlobReplication) error) (bool, error) {
	if candidate.Target == l.panicOn {
		panic("ledger fault")
	}
	l.mu.Lock()
	l.claimed = append(l.claimed, candidate)
	l.mu.Unlock()
	err := process(ctx, l.works[candidate])
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.failed = append(l.failed, candidate)
		return false, nil
	}
	l.present = append(l.present, candidate)
	return true, nil
}

func (l *ledger) RepairReplicaGaps(context.Context) (int64, error) { return l.repaired, l.repairErr }
func (l *ledger) ReplicaStates(context.Context) ([]app.ReplicaTargetState, error) {
	return l.states, nil
}

// memoryTarget is a storage target in memory; failing refuses every put and missing serves no blob.
type memoryTarget struct {
	mu      sync.Mutex
	blobs   map[string][]byte
	failing bool
	name    string
	log     *[]string
}

type memoryBlobStage struct {
	bytes.Buffer
}

func (m *memoryBlobStage) CreatedAt() time.Time { return time.Time{} }
func (m *memoryBlobStage) Open(context.Context) (app.BlobReader, error) {
	return readCloser{bytes.NewReader(m.Bytes())}, nil
}
func (m *memoryBlobStage) Hash() [32]byte { return sha256.Sum256(m.Bytes()) }
func (m *memoryBlobStage) Name() string   { return "" }
func (m *memoryBlobStage) Size() int64    { return int64(m.Len()) }
func (m *memoryBlobStage) Discard() error { return nil }

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

func (t *memoryTarget) Stage(context.Context) (app.StagedBlob, error) { return &memoryBlobStage{}, nil }
func (t *memoryTarget) Put(_ context.Context, name string, stage app.StagedBlob) error {
	if t.failing {
		return errors.New("target refuses writes")
	}
	reader, err := stage.Open(context.Background())
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.blobs[name] = data
	return nil
}
func (t *memoryTarget) Open(_ context.Context, name string) (app.BlobReader, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.log != nil {
		*t.log = append(*t.log, t.name)
	}
	data, ok := t.blobs[name]
	if !ok {
		return nil, app.ErrBlobMissing
	}
	return readCloser{bytes.NewReader(data)}, nil
}
func (t *memoryTarget) Delete(context.Context, string) error { return nil }

func blobOf(content string) app.Blob {
	return app.Blob{Name: "name-" + content, Hash: sha256.Sum256([]byte(content)), Size: int64(len(content))}
}

// TestReplicationNeedsAReachableSource: with no primary, a blob is copied only from a present replica this process can
// reach; none reachable is a failed attempt, never a silent success.
func TestReplicationNeedsAReachableSource(t *testing.T) {
	blob := blobOf("bytes")
	for name, work := range map[string]app.BlobReplication{
		"unknown source": {Blob: blob, Target: "fresh", Sources: []string{"unknown"}, Attempt: 1},
		"unknown target": {Blob: blob, Target: "gone", Sources: []string{"fresh"}, Attempt: 1},
	} {
		candidate := app.ReplicaCandidate{Hash: blob.Hash, Target: work.Target}
		repository := &ledger{works: map[app.ReplicaCandidate]app.BlobReplication{candidate: work}}
		service := &app.FileReplicationService{Repository: repository, Staging: &memoryTarget{}, Targets: map[string]app.BlobStorage{"fresh": &memoryTarget{blobs: map[string][]byte{}}}, Logger: zap.NewNop()}
		copied, err := service.Replicate(t.Context(), 1)
		require.NoError(t, err, name)
		require.Zero(t, copied, name)
		require.Equal(t, []app.ReplicaCandidate{candidate}, repository.failed, name)
	}
}

// TestReplicationTriesHealthySourcesFirstAndBlamesOnlyTargets: the source on a target
// whose circuit is open is tried last; a source that cannot serve falls through to the next; a lost source never trips the
// target's circuit, while repeated put failures open it and an open target starts no put.
func TestReplicationTriesHealthySourcesFirstAndBlamesOnlyTargets(t *testing.T) {
	blob := blobOf("payload")
	var opened []string
	down := &memoryTarget{blobs: map[string][]byte{blob.Name: []byte("payload")}, name: "down", log: &opened}
	empty := &memoryTarget{blobs: map[string][]byte{}, name: "empty", log: &opened}
	healthy := &memoryTarget{blobs: map[string][]byte{blob.Name: []byte("payload")}, name: "healthy", log: &opened}
	fresh := &memoryTarget{blobs: map[string][]byte{}}
	circuit := app.NewCircuitBreaker(1, time.Hour)
	circuit.Record("down", false)
	candidate := app.ReplicaCandidate{Hash: blob.Hash, Target: "fresh"}
	repository := &ledger{works: map[app.ReplicaCandidate]app.BlobReplication{
		candidate: {Blob: blob, Target: "fresh", Sources: []string{"down", "empty", "healthy"}, Attempt: 1}}}
	service := &app.FileReplicationService{Repository: repository, Staging: &memoryTarget{}, Circuit: circuit, Logger: zap.NewNop(),
		Targets: map[string]app.BlobStorage{"down": down, "empty": empty, "healthy": healthy, "fresh": fresh}}
	copied, err := service.Replicate(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, 1, copied)
	require.Equal(t, []string{"empty", "healthy"}, opened, "a closed-circuit source is tried before the open one, and a missing blob falls through")
	require.Equal(t, []byte("payload"), fresh.blobs[blob.Name])

	lost := app.ReplicaCandidate{Hash: blobOf("lost").Hash, Target: "fresh"}
	repository.works = map[app.ReplicaCandidate]app.BlobReplication{lost: {Blob: blobOf("lost"), Target: "fresh", Sources: []string{"empty"}, Attempt: 1}}
	for range 3 {
		_, err = service.Replicate(t.Context(), 1)
		require.NoError(t, err)
	}
	require.False(t, circuit.Down("fresh"), "a lost source is not the target's failure")

	fresh.failing = true
	repository.works = map[app.ReplicaCandidate]app.BlobReplication{candidate: {Blob: blob, Target: "fresh", Sources: []string{"healthy"}, Attempt: 2}}
	repository.claimed = nil
	_, err = service.Replicate(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, circuit.Down("fresh"), "a failed put trips the target's circuit")
	_, err = service.Replicate(t.Context(), 1)
	require.NoError(t, err)
	require.Len(t, repository.claimed, 1, "an open target starts no put, so its row is never claimed and uses no attempt")
}

// TestReplicationReportsTheLedgerAndKeepsGoing: rows added for a later target,
// lag and terminal rows logged from the ledger on every pass, and one failing row never stops the others.
func TestReplicationReportsTheLedgerAndKeepsGoing(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	source := &memoryTarget{blobs: map[string][]byte{}}
	works := map[app.ReplicaCandidate]app.BlobReplication{}
	for _, content := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		blob := blobOf(content)
		source.blobs[blob.Name] = []byte(content)
		works[app.ReplicaCandidate{Hash: blob.Hash, Target: "fresh"}] = app.BlobReplication{Blob: blob, Target: "fresh", Sources: []string{"source"}, Attempt: 1}
	}
	broken := blobOf("broken")
	works[app.ReplicaCandidate{Hash: broken.Hash, Target: "fresh"}] = app.BlobReplication{Blob: broken, Target: "fresh", Sources: []string{"source"}, Attempt: 8}
	repository := &ledger{works: works, repaired: 3, states: []app.ReplicaTargetState{{Target: "fresh", Pending: 11, Oldest: time.Minute, Terminal: 2}}}
	service := &app.FileReplicationService{Repository: repository, Staging: &memoryTarget{}, Logger: zap.New(core),
		Targets: map[string]app.BlobStorage{"source": source, "fresh": &memoryTarget{blobs: map[string][]byte{}}}}
	copied, err := service.Replicate(t.Context(), 20)
	require.NoError(t, err)
	require.Equal(t, 10, copied, "the failing row does not stop its siblings")
	require.Len(t, repository.failed, 1)
	require.Equal(t, 1, logs.FilterMessage("replica rows added for targets that lacked them").Len())
	require.Equal(t, 1, logs.FilterMessage("blob replicas exhausted their attempts").Len())
	require.Equal(t, 1, logs.FilterMessage("replication lag").Len())
	require.Equal(t, 1, logs.FilterMessage("blob replica source lost").Len())

	repository.repairErr = errors.New("ledger down")
	repository.works = nil
	_, err = service.Replicate(t.Context(), 1)
	require.ErrorContains(t, err, "repair replica gaps")
	require.NotNil(t, io.Discard)
}

type replicaSourceFault struct{ app.BlobStorage }

func (replicaSourceFault) Open(context.Context, string) (app.BlobReader, error) {
	panic("source adapter fault")
}

type replicaTargetFault struct{ app.BlobStorage }

func (replicaTargetFault) Put(context.Context, string, app.StagedBlob) error {
	panic("destination adapter fault")
}

func TestReplicationKeepsSiblingsMovingAfterSourceAndTargetFaults(t *testing.T) {
	content, other := blobOf("sound payload"), blobOf("unreadable payload")
	first := &memoryTarget{blobs: map[string][]byte{content.Name: []byte("tampered")}}
	healthy := &memoryTarget{blobs: map[string][]byte{content.Name: []byte("sound payload")}}
	destination := &memoryTarget{blobs: map[string][]byte{}}
	works := map[app.ReplicaCandidate]app.BlobReplication{}
	add := func(blob app.Blob, target string, sources ...string) {
		works[app.ReplicaCandidate{Hash: blob.Hash, Target: target}] = app.BlobReplication{Blob: blob, Target: target, Sources: sources}
	}
	add(content, "healthy", "corrupt", "valid")
	add(content, "ledger-fault", "corrupt", "valid")
	add(content, "destination-fault", "corrupt", "valid")
	add(other, "healthy", "source-fault")
	add(content, "stale-candidate", "corrupt", "valid")
	stale := app.ReplicaCandidate{Hash: content.Hash, Target: "stale-candidate"}
	work := works[stale]
	work.StartPut = func(context.Context) error { return app.ErrReplicaNotDue }
	works[stale] = work
	repository := &ledger{works: works, panicOn: "ledger-fault"}
	service := app.NewFileReplicationService(repository, &memoryTarget{}, map[string]app.BlobStorage{
		"corrupt": first, "valid": healthy, "healthy": destination, "source-fault": replicaSourceFault{},
		"destination-fault": replicaTargetFault{}, "stale-candidate": replicaTargetFault{},
	}, zap.NewNop())
	service.Circuit = app.NewCircuitBreaker(1, 0)
	service.Circuit.Record("destination-fault", false)
	copied, err := service.Replicate(t.Context(), 10)
	require.ErrorContains(t, err, "replica worker panicked for target ledger-fault")
	require.Equal(t, 1, copied)
	require.Equal(t, []byte("sound payload"), destination.blobs[content.Name], "reads fall back after corruption")
	require.Len(t, repository.failed, 3)
	require.True(t, service.Circuit.Down("destination-fault"), "a failing half-open probe keeps the circuit open")
	require.False(t, service.Circuit.Down("healthy"), "a source panic does not count against the destination")
	require.False(t, service.Circuit.Down("stale-candidate"), "a candidate that is no longer due cannot start a put")
}
