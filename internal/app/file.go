package app

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

type ArtifactFormat struct {
	Format  string          `json:"format"`
	Version json.RawMessage `json:"format_version"`
}

type FileStorageTarget struct {
	Name     string
	Kind     string
	Endpoint string
	Bucket   string
}

// BlobReplication copies a blob to one target from its present replicas, Sources in target priority order.
type BlobReplication struct {
	Blob
	Target  string
	Sources []string
	Attempt int32
	// StartPut records the attempt when the destination put starts: a source that cannot be
	// read or verified uses none.
	StartPut func(context.Context) error
}

// ReplicaCandidate is a ledger row due for replication: a committed blob's pending or failed replica on an enabled target.
type ReplicaCandidate struct {
	Hash   [32]byte
	Target string
}

// ReplicaTargetState is one enabled target's lag and terminal rows read from the ledger.
type ReplicaTargetState struct {
	Target   string
	Pending  int64
	Oldest   time.Duration
	Terminal int64
}

type ReplicaSelection struct {
	Limit           int32
	Cooling, Probes []string
}

type FileReplicationRepository interface {
	ReplicaCandidates(context.Context, ReplicaSelection) ([]ReplicaCandidate, error)
	// ReplicateBlob conditionally starts a due row, records attempts when the put starts, and settles the outcome in a
	// short transaction. Fetching and writing bytes run outside the database transaction.
	ReplicateBlob(context.Context, ReplicaCandidate, func(context.Context, BlobReplication) error) (bool, error)
	RepairReplicaGaps(context.Context) (int64, error)
	ReplicaStates(context.Context) ([]ReplicaTargetState, error)
}

var (
	ErrStageDeadline = errors.New("stage_deadline_exceeded")
	ErrFileSize      = errors.New("file exceeds size limit")
	ErrFileMIME      = errors.New("file MIME is not allowed")
	ErrFileQuota     = errors.New("storage bucket quota exceeded")
)
