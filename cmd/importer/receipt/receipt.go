package receipt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Refusal struct {
	Count           int64
	IDs             []uuid.UUID            `json:",omitempty"`
	IntegerKeys     []int64                `json:",omitempty"`
	Keys            []map[string]uuid.UUID `json:",omitempty"`
	SourceEventKeys []string               `json:",omitempty"`
}

type URLChange struct {
	SourceID  uuid.UUID `json:"source_id"`
	OldPath   string    `json:"old_path"`
	NewHandle string    `json:"new_handle"`
}

type FileCopy struct {
	SourceID  uuid.UUID  `json:"source_id"`
	TargetID  uuid.UUID  `json:"target_id"`
	OwnerID   uuid.UUID  `json:"owner_id"`
	CarrierID *uuid.UUID `json:"carrier_id,omitempty"`
	Reason    string     `json:"reason"`
}

type IDMapping struct {
	SourceID uuid.UUID `json:"source_id"`
	TargetID uuid.UUID `json:"target_id"`
}

type ReferenceFailure struct {
	SourceID    uuid.UUID  `json:"source_id"`
	Family      string     `json:"family"`
	ReferenceID *uuid.UUID `json:"reference_id,omitempty"`
	EventKey    string     `json:"event_key,omitempty"`
}

type Count struct {
	Read, Written, Skipped int64
	SkippedIDs, AlteredIDs []uuid.UUID
	SourceEventKeys        []string             `json:",omitempty"`
	SourceObjectKeys       []string             `json:",omitempty"` // legacy storage object names: private receipt only
	FailureReasons         map[uuid.UUID]string `json:",omitempty"`
	Refusals               map[string]Refusal   `json:",omitempty"`
	URLChanges             []URLChange          `json:",omitempty"`
	FileCopies             []FileCopy           `json:",omitempty"`
	Mappings               []IDMapping          `json:",omitempty"`
	ReferenceFailures      []ReferenceFailure   `json:",omitempty"`
}

type Report map[string]Count

// ReadOutcomes counts one row per source item and records the reason for each refusal.
func (r Report) ReadOutcomes(ctx context.Context, tx pgx.Tx, query string) error {
	type outcome struct {
		Area    string
		ID      uuid.UUID
		Written bool
		Reason  *string
	}
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return err
	}
	outcomes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[outcome])
	if err != nil {
		return err
	}
	for _, item := range outcomes {
		if item.Reason != nil {
			r.Refuse(item.Area, *item.Reason, item.ID)
		}
		count := r[item.Area]
		count.Read++
		if item.Written {
			count.Written++
		}
		r[item.Area] = count
	}
	return nil
}

// Refuse records rows the family observed but could not carry.
func (r Report) Refuse(area, reason string, ids ...uuid.UUID) {
	if len(ids) == 0 {
		return
	}
	entry := r[area]
	if entry.Refusals == nil {
		entry.Refusals = make(map[string]Refusal)
	}
	refusal := entry.Refusals[reason]
	refusal.Count += int64(len(ids))
	refusal.IDs = append(refusal.IDs, ids...)
	entry.Refusals[reason] = refusal
	entry.Skipped += int64(len(ids))
	entry.SkippedIDs = append(entry.SkippedIDs, ids...)
	r[area] = entry
}

// Write writes the private receipt to path, then each area's counts and refusal counts, without identifiers, to out:
// the job log shows what the import dropped.
func Write(path string, out io.Writer, report Report, elapsed time.Duration, census map[string]map[string]int64, trial bool) error {
	data, err := json.MarshalIndent(struct {
		Counts      Report
		WallSeconds float64
		Census      map[string]map[string]int64 `json:",omitempty"`
		Trial       bool                        `json:",omitempty"`
	}{report, elapsed.Seconds(), census, trial}, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".import-receipt-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.Write(append(data, '\n'))
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	var summary strings.Builder
	for _, area := range slices.Sorted(maps.Keys(report)) {
		count := report[area]
		fmt.Fprintf(&summary, "%s read=%d written=%d skipped=%d", area, count.Read, count.Written, count.Skipped)
		for _, reason := range slices.Sorted(maps.Keys(count.Refusals)) {
			fmt.Fprintf(&summary, " %s=%d", reason, count.Refusals[reason].Count)
		}
		summary.WriteByte('\n')
	}
	_, err = io.WriteString(out, summary.String())
	return err
}

func ImportJSON(ctx context.Context, source, target pgx.Tx, report Report, sourceSQL, writeSQL, reportCursor string, sourceArgs ...any) error {
	return ImportJSONWithTargetArgs(ctx, source, target, report, sourceSQL, writeSQL, reportCursor, nil, sourceArgs...)
}

func ImportJSONWithTargetArgs(ctx context.Context, source, target pgx.Tx, report Report, sourceSQL, writeSQL, reportCursor string, targetArgs []any, sourceArgs ...any) error {
	var payload []byte
	if err := source.QueryRow(ctx, sourceSQL, sourceArgs...).Scan(&payload); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, writeSQL, append([]any{pgx.QueryExecModeSimpleProtocol, string(payload)}, targetArgs...)...); err != nil {
		return err
	}
	var counts Report
	if err := target.QueryRow(ctx, "FETCH ALL FROM "+reportCursor).Scan(&counts); err != nil {
		return err
	}
	maps.Copy(report, counts)
	return nil
}
