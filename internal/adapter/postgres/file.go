package postgres

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ReplicaCandidates(ctx context.Context, selection app.ReplicaSelection) ([]app.ReplicaCandidate, error) {
	targets, err := unboundQueries(s.source).FileStorageTargets(ctx)
	if err != nil {
		return nil, mapErr(err)
	}
	enabled := make([]string, len(targets))
	for i, target := range targets {
		enabled[i] = target.Name
	}
	rows, err := unboundQueries(s.source).ClaimBlobReplicas(ctx, sqlc.ClaimBlobReplicasParams{
		BatchSize: selection.Limit, Cooling: selection.Cooling, Probes: selection.Probes, Enabled: enabled})
	if err != nil {
		return nil, mapErr(err)
	}
	candidates := make([]app.ReplicaCandidate, 0, len(rows))
	for _, row := range rows {
		candidate := app.ReplicaCandidate{Target: row.Target}
		copy(candidate.Hash[:], row.ContentHash)
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// ReplicateBlob copies one claimed replica: the claim with its attempt, and then the confirmation or failure, are short
// transactions; the copy itself runs in none, bounded by the caller's per-object deadline (parity-replication A2, A5, A6). No
// claim lock: two workers that start a row both put the same verified bytes under the same name.
func (s *Store) ReplicateBlob(ctx context.Context, candidate app.ReplicaCandidate, process func(context.Context, app.BlobReplication) error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	hash, target := candidate.Hash, candidate.Target
	var work app.BlobReplication
	claimed := false
	if err := writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		row, err := bound.q.StartBlobReplicaWork(ctx, sqlc.StartBlobReplicaWorkParams{Hash: hash[:], Target: target})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		claimed = true
		work = app.BlobReplication{Blob: app.Blob{Name: row.Name, Hash: hash, Size: row.Size}, Target: target, Sources: row.Sources,
			Attempt: row.Attempts + 1, StartPut: func(ctx context.Context) error {
				started, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (int64, error) {
					return bound.q.StartBlobReplicaPut(ctx, sqlc.StartBlobReplicaPutParams{Hash: hash[:], Target: target})
				})
				if err == nil && started == 0 {
					// the row became present or exhausted after its start: no put begins
					return app.ErrReplicaNotDue
				}
				return err
			}}
		return nil
	}); err != nil || !claimed {
		return false, mapErr(err)
	}
	copyErr := process(ctx, work)
	if errors.Is(copyErr, app.ErrReplicaNotDue) {
		return false, nil
	}
	if ctx.Err() != nil && copyErr != nil {
		// Shutdown leaves an unfinished row retryable, with any started attempt already recorded.
		return false, ctx.Err()
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	present, err := writeValue(settle, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		if copyErr != nil {
			return false, bound.q.FailBlobReplica(ctx, sqlc.FailBlobReplicaParams{Hash: hash[:], Target: target})
		}
		confirmed, err := bound.q.ConfirmBlobReplica(ctx, sqlc.ConfirmBlobReplicaParams{Hash: hash[:], Target: target})
		return confirmed > 0, err
	})
	return present, mapErr(err)
}

func (s *Store) RepairReplicaGaps(ctx context.Context) (int64, error) {
	const batchSize = 1000
	var hashes [][]byte
	var destinations []string
	err := s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, bound *BoundStore) error {
		targets, err := enabledReplicaTargets(ctx, bound.q)
		if err != nil || len(targets) == 0 {
			return err
		}
		gaps := make([][][]byte, len(targets))
		start := []byte{}
		for len(gaps[0]) < batchSize {
			page, err := bound.q.ScanReplicaGapWindow(ctx, sqlc.ScanReplicaGapWindowParams{StartHash: start, Targets: targets, WindowSize: batchSize})
			if err != nil {
				return err
			}
			for _, row := range page {
				if !row.Committed {
					continue
				}
				for i, target := range targets {
					if len(gaps[i]) < batchSize && !slices.Contains(row.Covered, target) {
						gaps[i] = append(gaps[i], row.ContentHash)
					}
				}
			}
			if len(page) < batchSize {
				break
			}
			// Appending zero advances the inclusive bytea bound past this key.
			start = append(slices.Clone(page[len(page)-1].ContentHash), 0)
		}
		// Use the original target-name, then hash order even when gaps cross windows.
		for i, found := range gaps {
			for _, hash := range found[:min(len(found), batchSize-len(hashes))] {
				hashes = append(hashes, hash)
				destinations = append(destinations, targets[i])
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (int64, error) {
		if len(hashes) == 0 {
			return 0, nil
		}
		return bound.q.RepairReplicaGaps(ctx, sqlc.RepairReplicaGapsParams{Hashes: hashes, Targets: destinations})
	})
}

func (s *Store) ReplicaStates(ctx context.Context) ([]app.ReplicaTargetState, error) {
	var states []app.ReplicaTargetState
	err := s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, bound *BoundStore) error {
		targets, err := enabledReplicaTargets(ctx, bound.q)
		if err != nil {
			return err
		}
		rows, err := bound.q.ReplicaTargetStates(ctx, targets)
		if err != nil {
			return err
		}
		states = make([]app.ReplicaTargetState, 0, len(rows))
		for _, row := range rows {
			states = append(states, app.ReplicaTargetState{Target: row.Target, Pending: row.Pending, Terminal: row.Terminal,
				Oldest: time.Duration(row.OldestSeconds * float64(time.Second))})
		}
		return nil
	})
	return states, err
}

func enabledReplicaTargets(ctx context.Context, queries *sqlc.Queries) ([]string, error) {
	rows, err := queries.FileStorageTargets(ctx, true)
	if err != nil {
		return nil, err
	}
	targets := make([]string, len(rows))
	for i, row := range rows {
		targets[i] = row.Name
	}
	return targets, nil
}

func (s *Store) FileStorageTargets(ctx context.Context) ([]app.FileStorageTarget, error) {
	rows, err := unboundQueries(s.source).FileStorageTargets(ctx)
	if err != nil {
		return nil, mapErr(err)
	}
	return storageTargetsOf(rows), nil
}

func (s *Store) SampleFileReplicaMetrics(ctx context.Context, openTargets []string) (app.ReplicaMetrics, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.ReplicaMetrics, error) {
		row, err := bound.q.SampleFileReplicaMetrics(ctx, openTargets)
		return app.ReplicaMetrics{Pending: row.Pending, UnderReplicated: row.UnderReplicated, NeverVerified: row.NeverVerified,
			Terminal: row.Terminal, OldestPendingSeconds: row.OldestPendingSeconds, LastSuccessAgeSeconds: row.LastSuccessAgeSeconds}, mapErr(err)
	})
}

func storageTargetsOf(rows []sqlc.StorageTarget) []app.FileStorageTarget {
	result := make([]app.FileStorageTarget, 0, len(rows))
	for _, row := range rows {
		bucket := ""
		if row.Bucket != nil {
			bucket = *row.Bucket
		}
		result = append(result, app.FileStorageTarget{Bucket: bucket, Name: row.Name, Kind: row.Kind, Endpoint: row.Endpoint})
	}
	return result
}
