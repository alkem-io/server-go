// Package posts imports every legacy post (callouts of every owner, responses, form responses, calendar events, forum
// discussions), their document children, phases, comments rooms and kind data (PST01-PST15,
// FOR01). It runs after the actor and space families, whose entities are the posts' parents.
package posts

import (
	"bytes"
	"compress/zlib"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/cmd/importer/spine"
)

var (
	//go:embed source.sql
	sourceSQL string
	//go:embed write.sql
	writeSQL string
	//go:embed insert.sql
	insertSQL string
	//go:embed phases_source.sql
	phasesSourceSQL string
	//go:embed phases_write.sql
	phasesWriteSQL string
	//go:embed comments_source.sql
	commentsSourceSQL string
	//go:embed scalars.sql
	scalarsSQL string
	//go:embed kinds_source.sql
	kindsSourceSQL string
	//go:embed kinds_prepare.sql
	kindsPrepareSQL string
	//go:embed kinds_write.sql
	kindsWriteSQL string
)

type post struct {
	ID                                   uuid.UUID
	ParentID, SourceProfileID            *uuid.UUID
	Category, LegacyHandle               *string
	Creator, PublishedBy                 *uuid.UUID
	CreatorAbsent, PublisherAbsent       bool
	CreatedAt, UpdatedAt                 time.Time
	PublishedAt                          *time.Time
	Status, SourceKind                   string
	ContentKind, ResponseKind, EventType *string
	AllowedTypes                         []string `json:",omitempty"`
	ResponsePolicy, Settings             json.RawMessage
	ResponseDefaults                     json.RawMessage `json:",omitempty"`
	CommentsEnabled, WholeDay            *bool
	StartDate, Privacy                   *string
	DurationMinutes                      *int
	SortOrder                            int
	RollUp, CorePresent                  bool
}

type document struct {
	ID                        uuid.UUID
	ParentID, SourceProfileID *uuid.UUID
	DocType                   *string
	Role                      string
	Settings                  json.RawMessage
	Creator                   *uuid.UUID
	CreatorAbsent             bool
	CreatedAt, UpdatedAt      time.Time
	ContentUpdate, Content    *string
	LegacyHandle              *string
	SourceTable               string
	SourceID                  uuid.UUID
}

type startingBoard struct {
	PostID, SourceID uuid.UUID
	Creator          *uuid.UUID
	SourceProfileID  *uuid.UUID
	CreatedAt        time.Time
	Content          string
	LegacyHandle     *string
}

type source struct {
	Posts     []post
	Documents []document
	Boards    []startingBoard
	Refused   map[string][]uuid.UUID
	Forms     json.RawMessage
	Forum     json.RawMessage
}

// importPosts is the posts family: one projection, one write, the comments history, then phases/comments and kind data.
func importPosts(ctx context.Context, read, target pgx.Tx, report actors.Report, synapse pgx.Tx, timezone string) error {
	var data source
	if err := read.QueryRow(ctx, sourceSQL).Scan(&data); err != nil {
		return fmt.Errorf("posts source: %w", err)
	}
	posts := data.Posts
	err := checkPosts(posts)
	if err != nil {
		return err
	}
	if err = placeDiscussions(ctx, target, posts); err != nil {
		return err
	}
	if err = mapSpaceParents(ctx, target, posts); err != nil {
		return err
	}
	documents, err := withStartingBoards(data.Documents, data.Boards)
	if err != nil {
		return err
	}
	if err = mintHandles(ctx, target, posts, documents, report); err != nil {
		return err
	}
	payload, err := json.Marshal([]any{posts, documents, data.Forum, data.Forms, sourceRefusals(data.Refused)})
	if err != nil {
		return err
	}
	if _, err = target.Exec(ctx, writeSQL+spine.ParkMissingUsersSQL+insertSQL, pgx.QueryExecModeSimpleProtocol, string(payload), timezone); err != nil {
		return fmt.Errorf("posts write: %w", err)
	}
	var counts actors.Report
	if err = target.QueryRow(ctx, `FETCH ALL FROM import_posts_report`).Scan(&counts); err != nil {
		return err
	}
	for k, v := range counts {
		report[k] = v
	}
	var selected json.RawMessage
	if err = target.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(jsonb_build_object('post_id',"ID",'source_kind',"SourceKind") ORDER BY "ID"),'[]') FROM import_posts`).Scan(&selected); err != nil {
		return err
	}
	if err = commentsHistory(ctx, read, synapse, target, selected, report); err != nil {
		return err
	}
	return details(ctx, read, target, report, selected)
}

type refusal struct {
	ID     uuid.UUID `json:"id"`
	Area   string    `json:"area"`
	Reason string    `json:"reason"`
}

// sourceAreas names the coverage area of each source refusal class.
var sourceAreas = map[string]string{"orphaned_callout": "PST01", "orphaned_contribution": "PST02", "orphaned_post": "PST02",
	"orphaned_calendar_event": "PST12", "orphaned_discussion": "FOR01", "orphaned_form_response": "PST11", "orphaned_document": "PST08"}

func sourceRefusals(classes map[string][]uuid.UUID) []refusal {
	out := []refusal{}
	for reason, ids := range classes {
		for _, id := range ids {
			out = append(out, refusal{ID: id, Area: sourceAreas[reason], Reason: reason})
		}
	}
	return out
}

// checkPosts stops the import on a framing or response type outside the declared correspondence;
// a post with no source core is refused in write.sql with its area.
func checkPosts(all []post) error {
	for _, p := range all {
		if p.ContentKind == nil {
			return fmt.Errorf("post source: framing outside the declared kind correspondence")
		}
		if len(p.AllowedTypes) > 1 || (len(p.AllowedTypes) == 1 && p.ResponseKind == nil) {
			return fmt.Errorf("post source: unsupported response kind")
		}
	}
	return nil
}

func placeDiscussions(ctx context.Context, target pgx.Tx, posts []post) error {
	rows, err := target.Query(ctx, `SELECT handle,id FROM entity WHERE entity_type='forum_category'`)
	if err != nil {
		return err
	}
	categories := map[string]uuid.UUID{}
	for rows.Next() {
		var handle string
		var id uuid.UUID
		if err = rows.Scan(&handle, &id); err != nil {
			return err
		}
		categories[handle] = id
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for i := range posts {
		if posts[i].Category != nil {
			if id, ok := categories[*posts[i].Category]; ok {
				posts[i].ParentID = &id
			}
		}
	}
	return nil
}

// mapSpaceParents moves each post under the new id of its space or template content space: both are regenerated as v7
// on import and the space family leaves the map in import_entity_ids.
func mapSpaceParents(ctx context.Context, target pgx.Tx, posts []post) error {
	rows, err := target.Query(ctx, `SELECT source_id,target_id FROM import_entity_ids WHERE source_table IN ('space','template_content_space')`)
	if err != nil {
		return fmt.Errorf("space id map: %w", err)
	}
	ids := map[uuid.UUID]uuid.UUID{}
	for rows.Next() {
		var legacy, id uuid.UUID
		if err = rows.Scan(&legacy, &id); err != nil {
			return err
		}
		ids[legacy] = id
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for i := range posts {
		if p := posts[i].ParentID; p != nil {
			if id, ok := ids[*p]; ok {
				posts[i].ParentID = &id
			}
		}
	}
	return nil
}

// mintHandles allocates each post's handle under its actual parent from the legacy nameID.
// Only items whose parent is in the target or is itself placed here are offered: the rest are refused by write.sql.
func mintHandles(ctx context.Context, target pgx.Tx, posts []post, documents []document, report actors.Report) error {
	placed, err := placedParents(ctx, target, posts, documents)
	if err != nil {
		return err
	}
	var intents []spine.PreparedHandleIntent
	for i := range documents {
		d := &documents[i]
		if d.LegacyHandle == nil || d.ParentID == nil || !placed[*d.ParentID] { // office documents carry no nameID
			continue
		}
		intent := spine.PreparedHandleIntent{EntityID: d.ID, EntityType: "document", Scope: d.ParentID, MintInput: d.LegacyHandle, Kind: "document"}
		intent.Source.Table, intent.Source.Key = d.Role, &d.ID
		intents = append(intents, intent)
	}
	for i := range posts {
		p := &posts[i]
		if !p.offered(placed) {
			continue
		}
		intent := spine.PreparedHandleIntent{EntityID: p.ID, EntityType: "post", Scope: p.ParentID, MintInput: p.LegacyHandle, Kind: "post"}
		intent.Source.Table, intent.Source.Key = p.SourceKind, &p.ID
		intents = append(intents, intent)
	}
	proposal, err := spine.PrepareHandles(ctx, target, intents)
	if err != nil {
		return err
	}
	var changed []uuid.UUID
	for _, h := range proposal.Handles {
		// A served legacy URL changes when the minted handle differs; a response wrapper and a form response had none.
		if h.Intent.EntityType == "post" && h.Intent.Source.Table != "contribution" && h.Intent.Source.Table != "form_response" &&
			*h.Intent.MintInput != h.Handle {
			changed = append(changed, h.Intent.EntityID)
		}
		*h.Intent.MintInput = h.Handle
	}
	report["PST01/served_url"] = actors.Count{Written: int64(len(changed)), AlteredIDs: changed}
	return nil
}

// offered: a post gets a handle when it carries a legacy one, has its source core and sits under a placed parent.
func (p *post) offered(placed map[uuid.UUID]bool) bool {
	return p.LegacyHandle != nil && p.ParentID != nil && p.CorePresent && placed[*p.ParentID]
}

// placedParents is every parent in the target plus every complete post placed under one: a response sits under a
// callout, a document under either, so two passes over the posts cover the tree (post->post max_depth 1).
func placedParents(ctx context.Context, target pgx.Tx, posts []post, documents []document) (map[uuid.UUID]bool, error) {
	var parents []uuid.UUID
	for _, p := range posts {
		if p.ParentID != nil {
			parents = append(parents, *p.ParentID)
		}
	}
	for _, d := range documents {
		if d.ParentID != nil {
			parents = append(parents, *d.ParentID)
		}
	}
	rows, err := target.Query(ctx, `SELECT id FROM entity WHERE id=ANY($1)`, parents)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	placed := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		placed[id] = true
	}
	for range 2 {
		for _, p := range posts {
			if p.ParentID != nil && p.CorePresent && placed[*p.ParentID] {
				placed[p.ID] = true
			}
		}
	}
	return placed, err
}

// withStartingBoards adds each nonempty legacy starting board as a response_default document under its callout with its
// decoded snapshot (base64 -> zlib -> UTF-8 base64 Yjs-V2 -> bytes).
func withStartingBoards(documents []document, boards []startingBoard) ([]document, error) {
	for _, b := range boards {
		snapshot, err := decodeBoard(b.Content)
		if err != nil {
			return nil, fmt.Errorf("starting board of post %s: %w", b.PostID, err)
		}
		id, err := uuid.NewV7()
		if err != nil {
			return nil, err
		}
		docType, content, parent := "excalidraw", base64.StdEncoding.EncodeToString(snapshot), b.PostID
		documents = append(documents, document{ID: id, ParentID: &parent, SourceProfileID: b.SourceProfileID, DocType: &docType,
			Role: "response_default", Settings: json.RawMessage(`{}`), Creator: b.Creator,
			CreatedAt: b.CreatedAt, UpdatedAt: b.CreatedAt, Content: &content, LegacyHandle: b.LegacyHandle,
			SourceTable: "callout_contribution_defaults", SourceID: b.SourceID})
	}
	for _, d := range documents {
		if d.DocType == nil {
			return nil, fmt.Errorf("document source: type outside the declared correspondence")
		}
	}
	return documents, nil
}

func decodeBoard(content string) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(content)
	if err != nil {
		return nil, err
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	text, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(string(text)))
}

func details(ctx context.Context, read, target pgx.Tx, report actors.Report, selected json.RawMessage) error {
	comments := strings.ReplaceAll(strings.TrimSuffix(strings.TrimSpace(commentsSourceSQL), ";"), "__SELECTED_JSON__", "$1")
	if err := actors.ImportJSON(ctx, read, target, report, strings.Replace(phasesSourceSQL, "__COMMENTS_QUERY__", comments, 1),
		phasesWriteSQL, "import_post_phase_report", selected); err != nil {
		return fmt.Errorf("post phases: %w", err)
	}
	if err := actors.ImportJSON(ctx, read, target, report, kindsSourceSQL,
		kindsPrepareSQL+kindsWriteSQL, "import_post_kinds_report", selected); err != nil {
		return fmt.Errorf("post kinds: %w", err)
	}
	return nil
}

// Scalars runs after the generic profile pass and copies the registered owner's scalars to each scalar-only copy.
func Scalars(ctx context.Context, _, target pgx.Tx, report actors.Report) error {
	if _, err := target.Exec(ctx, scalarsSQL); err != nil {
		return fmt.Errorf("post scalar copies: %w", err)
	}
	var counts actors.Report
	if err := target.QueryRow(ctx, `FETCH ALL FROM import_post_scalars_report`).Scan(&counts); err != nil {
		return err
	}
	for k, v := range counts {
		report[k] = v
	}
	return nil
}
