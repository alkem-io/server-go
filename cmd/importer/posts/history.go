package posts

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

//go:embed comments_history.sql
var commentsHistorySQL string

// Family is the posts family bound to the same-capture Synapse source the history family reads (nil when none is given).
func Family(synapse pgx.Tx, timezone string) actors.Family {
	return func(ctx context.Context, read, target pgx.Tx, report actors.Report) error {
		return importPosts(ctx, read, target, report, synapse, timezone)
	}
}

type commentsOwner struct {
	Post uuid.UUID  `json:"post_id"`
	Room *uuid.UUID `json:"source_room_id"`
}

// commentsHistory decides for every selected post with a source comments room whether that room carries admitted
// history in the same-capture Synapse: HISTORY keeps the source room and its date,
// EXAMINED_EMPTY initialises a native child, any other result (UNKNOWN is never false) or a missing one stops the import.
func commentsHistory(ctx context.Context, read, synapse, target pgx.Tx, selected json.RawMessage, report actors.Report) error {
	owners, rooms, err := sourceRooms(ctx, read, selected)
	if err != nil || len(rooms) == 0 {
		return err
	}
	if synapse == nil {
		return fmt.Errorf("comments history: %d source comments rooms need the same-capture Synapse (--synapse-dsn-file)", len(rooms))
	}
	codes, err := historyCodes(ctx, synapse, rooms)
	if err != nil {
		return err
	}
	type pair struct {
		Room       uuid.UUID `json:"room_id"`
		Post       uuid.UUID `json:"post_id"`
		HasHistory bool      `json:"has_history"`
	}
	pairs, unknown, history := []pair{}, 0, 0
	for _, o := range owners {
		switch codes[*o.Room] {
		case "HISTORY":
			pairs, history = append(pairs, pair{*o.Room, o.Post, true}), history+1
		case "EXAMINED_EMPTY":
			pairs = append(pairs, pair{*o.Room, o.Post, false})
		default:
			unknown++
		}
	}
	if unknown > 0 {
		return fmt.Errorf("comments history: %d source comments rooms are unknown in the same capture", unknown)
	}
	encoded, err := json.Marshal(pairs)
	if err != nil {
		return err
	}
	if _, err = target.Exec(ctx, `INSERT INTO import_comments_history SELECT * FROM jsonb_to_recordset($1::jsonb)
 h(room_id uuid,post_id uuid,has_history boolean)`, string(encoded)); err != nil {
		return err
	}
	report["PST06/history"] = actors.Count{Read: int64(len(pairs)), Written: int64(history), Skipped: int64(len(pairs) - history)}
	return nil
}

// sourceRooms binds each selected post to its source comments room through the unchanged comments source query.
func sourceRooms(ctx context.Context, read pgx.Tx, selected json.RawMessage) ([]commentsOwner, []uuid.UUID, error) {
	var raw json.RawMessage
	comments := strings.ReplaceAll(strings.TrimSuffix(strings.TrimSpace(commentsSourceSQL), ";"), "__SELECTED_JSON__", "$1")
	if err := read.QueryRow(ctx, comments, selected).Scan(&raw); err != nil {
		return nil, nil, fmt.Errorf("comments source: %w", err)
	}
	var all []commentsOwner
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, nil, err
	}
	owners, seen := []commentsOwner{}, map[uuid.UUID]bool{}
	var rooms []uuid.UUID
	for _, o := range all {
		if o.Room == nil {
			continue
		}
		owners = append(owners, o)
		if !seen[*o.Room] {
			seen[*o.Room], rooms = true, append(rooms, *o.Room)
		}
	}
	return owners, rooms, nil
}

// historyCodes runs the unchanged same-capture history query (comments_history.sql) for the rooms.
func historyCodes(ctx context.Context, synapse pgx.Tx, rooms []uuid.UUID) (map[uuid.UUID]string, error) {
	wanted, err := json.Marshal(rooms)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err = synapse.QueryRow(ctx, strings.Replace(strings.TrimSuffix(strings.TrimSpace(commentsHistorySQL), ";"), "__ROOM_IDS__", "$1", 1),
		string(wanted)).Scan(&raw); err != nil {
		return nil, fmt.Errorf("comments history: %w", err)
	}
	var results []struct {
		Room uuid.UUID `json:"source_room_id"`
		Code string    `json:"code"`
	}
	if err = json.Unmarshal(raw, &results); err != nil {
		return nil, err
	}
	codes := make(map[uuid.UUID]string, len(results))
	for _, r := range results {
		codes[r.Room] = r.Code
	}
	return codes, nil
}
