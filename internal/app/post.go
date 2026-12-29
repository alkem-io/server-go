package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type PostRepository interface {
	ReadScope
	ReadPosts(context.Context, uuid.UUID, []PostReadRequest) ([]PostPage, error)
}

type PostService struct {
	Repository  PostRepository
	Tx          Transactor
	Boot        *BootService
	Schemas     *kind.Schemas
	EditSchemas *kind.Schemas
}

// PostCanPrivilege is the privilege operand of a hydrated Post can flag.
func PostCanPrivilege(field string) string {
	switch field {
	case "read":
		return "READ"
	case "update", "publish", "manageColumns":
		return "UPDATE"
	case "delete":
		return "DELETE"
	case "respond", "react", "vote":
		return "CONTRIBUTE"
	case "move":
		return "MOVE"
	case "moveTask":
		return "MOVE_TASK"
	case "share":
		return "PUBLIC_SHARE"
	}
	return ""
}

type PostDocument struct {
	ID               uuid.UUID            `json:"id"`
	Parent           uuid.UUID            `json:"parent_id"`
	Space            uuid.UUID            `json:"space_id"`
	ContentKind      string               `json:"content_kind"`
	ResponseKind     *string              `json:"response_kind"`
	ResponsePolicy   map[string]any       `json:"response_policy"`
	ResponseDefaults map[string]any       `json:"response_defaults"`
	Settings         map[string]any       `json:"settings"`
	SortOrder        int                  `json:"sort_order"`
	Status           string               `json:"status"`
	PublishedAt      *time.Time           `json:"published_at"`
	CreatedAt        time.Time            `json:"created_at"`
	UpdatedAt        time.Time            `json:"updated_at"`
	Activity         time.Time            `json:"activity"`
	CommentsEnabled  bool                 `json:"comments_enabled"`
	Privileges       []string             `json:"privileges"`
	Events           []string             `json:"events"`
	ResponseCount    int                  `json:"response_count"`
	Stage            *PostStage           `json:"stage"`
	Links            []ActorLink          `json:"links"`
	Reactions        PostReactions        `json:"reactions"`
	MyReaction       *string              `json:"my_reaction"`
	Responses        map[string]*PostPage `json:"-"`
	BoardTasks       []*PostDocument      `json:"-"`
	BoardColumns     *TaskColumnSet       `json:"-"`
	ContentDocument  uuid.UUID            `json:"-"`
	BoardChild       bool                 `json:"-"`
	ReferenceOnly    bool                 `json:"-"`

	AllowedResponseTypes []string           `json:"allowed_response_types"`
	ResponseCounts       PostResponseCounts `json:"-"`
}

type PostStage struct {
	ID          uuid.UUID       `json:"id"`
	Name        string          `json:"name"`
	Description *string         `json:"description"`
	SortOrder   int             `json:"sort_order"`
	Settings    json.RawMessage `json:"settings"`
	Current     bool            `json:"current"`
}

type PostReactions struct {
	Total      int         `json:"total"`
	Allowed    []string    `json:"allowed"`
	ByEmoji    []PostEmoji `json:"by_emoji"`
	Mine       *string
	Actors     []PostReactor
	ReadActors bool
}

type PostReactor struct {
	Actor uuid.UUID
	Emoji string
	At    time.Time
}

type PostEmoji struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
}

type PostFilter struct {
	ID            *uuid.UUID          `json:"id,omitempty"`
	Parent        *uuid.UUID          `json:"parent,omitempty"`
	Stage         *uuid.UUID          `json:"stage,omitempty"`
	Kinds         []string            `json:"kinds,omitempty"`
	ResponseKinds []string            `json:"response_kinds,omitempty"`
	Tags          []string            `json:"tags,omitempty"`
	Labels        []uuid.UUID         `json:"labels,omitempty"`
	Mine          bool                `json:"mine"`
	Order         string              `json:"ordering"`
	Channel       PostResponseChannel `json:"channel,omitempty"`
}

type PostResponseChannel string

const (
	PostResponsesOrdinary    PostResponseChannel = "ORDINARY"
	PostResponsesSubmissions PostResponseChannel = "SUBMISSIONS"
)

func (channel PostResponseChannel) ForPost(postKind string) PostResponseChannel {
	if channel != "" {
		return channel
	}
	if postKind == "form" {
		return PostResponsesSubmissions
	}
	return PostResponsesOrdinary
}

type PostResponseCounts struct {
	Ordinary, Submissions int
}

func (counts PostResponseCounts) Count(channel PostResponseChannel, postKind string) int {
	if channel.ForPost(postKind) == PostResponsesSubmissions {
		return counts.Submissions
	}
	return counts.Ordinary
}

type PostCursor struct {
	ID            uuid.UUID `json:"id"`
	SortOrder     int       `json:"sort_order"`
	CreatedAt     time.Time `json:"created_at"`
	LastMessageAt time.Time `json:"last_message_at"`
	Filter        string    `json:"filter"`
}

func (c PostCursor) Encode() (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (f PostFilter) cursor(after *string) (PostCursor, string, error) {
	raw, err := json.Marshal(f)
	if err != nil {
		return PostCursor{}, "", err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(raw))
	c := PostCursor{}
	if after != nil {
		decoded, err := base64.RawURLEncoding.DecodeString(*after)
		if err != nil || json.Unmarshal(decoded, &c) != nil || c.ID == uuid.Nil || c.Filter != fingerprint {
			return c, "", domain.ErrInvalid
		}
	}
	return c, fingerprint, nil
}

type PostReadRequest struct {
	PostFilter
	Key             string              `json:"key"`
	First           int                 `json:"first"`
	After           PostCursor          `json:"after"`
	ResponseChannel PostResponseChannel `json:"-"`
	Fingerprint     string              `json:"-"`
	Fields          PostReadFields      `json:"-"`
}

type PostPage struct {
	Key         string          `json:"key"`
	Parent      *uuid.UUID      `json:"parent"`
	Readable    bool            `json:"readable"`
	Total       int             `json:"total"`
	Rows        []*PostDocument `json:"rows"`
	Headers     BootDocument    `json:"-"`
	HasNext     bool            `json:"-"`
	HasPrevious bool            `json:"-"`
	TagCounts   []TagCount      `json:"-"`
	Cursors     []string        `json:"-"`
}

type PostSelection struct {
	Key      string
	Filter   PostFilter
	First    int
	After    *string
	Children []PostSelection
}

type PostReadFields struct {
	Content, Rooms, Reactions, Reactors, Columns, Tasks bool
	Selected, TaskSelected, DocumentFields              []string
	ParentSelected                                      []string `json:",omitempty"`
	ReactionFields                                      []string
	PollVotes, PollVoters, TagCounts                    bool
	ContributorRefsOnly                                 bool               `json:"-"`
	ContributorRelations                                *PlatformSelection `json:"-"`
	ContributorTypes                                    []string           `json:"-"`
	Spaces                                              bool               `json:"-"` // SpacesContent.spaces' faces
	HeaderSelection                                     *SpaceSelection    `json:"-"`
	PostCan, TaskCan, DocumentCan                       []string           `json:"-"`
	OrderOnly                                           bool               `json:"-"`
	Issuers, Payloads                                   bool               `json:"-"` // attestations' issuer and payloadFile
}

func (f PostReadFields) NeedsBoard() bool { return f.Columns || f.Tasks }

func (f PostReadFields) NestedFaceFields() []string {
	var fields []string
	for _, field := range []string{"contributors", "counts", "framing", "framingKind"} {
		if slices.Contains(f.Selected, field) || slices.Contains(f.TaskSelected, field) || slices.Contains(f.ParentSelected, field) {
			fields = append(fields, field)
		}
	}
	return fields
}

func (f PostReadFields) Selects(field string) bool {
	return f.Selected == nil || slices.Contains(f.Selected, field)
}

func (f PostReadFields) TasksNeedHeaders() bool {
	return f.TaskSelected == nil || slices.ContainsFunc(f.TaskSelected, func(field string) bool {
		return field != "id" && field != "__typename"
	})
}

func (f PostReadFields) selectsFaceField(header *NodeHeader, field string, parent bool) bool {
	if slices.Contains([]string{"reactors", "reactionAllowed", "pollVotes"}, field) {
		return false
	}
	if header.Type != "post" {
		return true
	}
	if field == "framingKind" && kind.PostOwnsColumns(faceContentKind(header)) && slices.Contains(f.PostCan, "moderateResponses") {
		return true
	}
	if parent {
		return slices.Contains(f.ParentSelected, field)
	}
	if !slices.Contains([]string{"reactions", "content", "contributors", "counts", "selectedIds", "framing", "framingKind"}, field) {
		return true
	}
	post := cmp.Or(header.Post, header.PostExtras)
	if post == nil {
		return true
	}
	if post.BoardChild {
		return f.SelectsTask(field)
	}
	return f.Selects(field)
}

func (f PostReadFields) SelectsTask(field string) bool {
	return f.TaskSelected == nil || slices.Contains(f.TaskSelected, field)
}

type PostReadResult struct {
	Posts     map[uuid.UUID]*PostDocument
	Headers   BootDocument
	Page      *PostPage
	cardPages map[uuid.UUID]map[string]*PostPage
}

func (s *PostService) Read(ctx context.Context, filter PostFilter, first int, after *string, selections []PostSelection, fields ...PostReadFields) (*PostReadResult, error) {
	request, err := newPostReadRequest("root", filter, first, after)
	if err != nil {
		return nil, err
	}
	var selection PostReadFields
	if len(fields) > 0 {
		selection = fields[0]
	}
	return s.read(ctx, []PostReadRequest{request}, map[string][]PostSelection{"root": selections}, selection)
}

func (s *PostService) read(ctx context.Context, requests []PostReadRequest, children map[string][]PostSelection, fields PostReadFields) (*PostReadResult, error) {
	return readDocument(ctx, s.Repository, func(ctx context.Context) (*PostReadResult, error) {
		result := &PostReadResult{Posts: map[uuid.UUID]*PostDocument{}, Headers: BootDocument{}}
		if err := s.readPages(ctx, result, requests, children, fields); err != nil {
			return nil, err
		}
		if fields.OrderOnly {
			return result, nil
		}
		return result, s.finishRead(ctx, result, fields)
	})
}

func (s *PostService) finishRead(ctx context.Context, result *PostReadResult, fields PostReadFields) error {
	if fields.Columns {
		if err := s.decodeTaskColumns(result.Posts); err != nil {
			return err
		}
	}
	if err := s.loadHeaders(ctx, result, fields); err != nil || s.Boot.Reader == nil {
		return err
	}
	if err := s.Boot.Reader.loadPostFaces(ctx, result.Headers, postFaceSelection(result.Posts, fields)); err != nil {
		return err
	}
	if fields.HeaderSelection == nil && (fields.Reactors || fields.Issuers) {
		return s.loadHeaders(ctx, result, fields)
	}
	return nil
}

func (s *PostService) loadCardResponses(ctx context.Context, listing *SubtreeListing, selections []PostSelection, fields PostReadFields) error {
	var requests []PostReadRequest
	children := map[string][]PostSelection{}
	cardPages := map[uuid.UUID]map[string]*PostPage{}
	for _, id := range listing.Rows {
		header := listing.Headers[id]
		if header == nil || header.Type != "post" || !header.Has("READ") {
			continue
		}
		var err error
		requests, err = appendResponseRequests(requests, children, id, faceContentKind(header), selections)
		if err != nil {
			return err
		}
		cardPages[id] = map[string]*PostPage{}
	}
	if len(requests) == 0 {
		return nil
	}
	result := &PostReadResult{Posts: map[uuid.UUID]*PostDocument{}, Headers: BootDocument{}, cardPages: cardPages}
	if err := s.readPages(ctx, result, requests, children, fields); err != nil {
		return err
	}
	if err := s.finishRead(ctx, result, fields); err != nil {
		return err
	}
	for id, pages := range cardPages {
		listing.Headers[id].ResponsePages = pages
	}
	return nil
}

func postFaceSelection(posts map[uuid.UUID]*PostDocument, fields PostReadFields) SpaceSelection {
	selection := fields.faceSelection()
	selectedFraming := fields.Selects("framing") || fields.Selects("framingKind")
	selectedPolicy := fields.Selects("responsePolicy")
	needsModeration := slices.Contains(fields.PostCan, "moderateResponses")
	policy := slices.Contains(fields.ParentSelected, "responsePolicy")
	content := len(posts) > 0 && slices.Contains(fields.ParentSelected, "content")
	for _, post := range posts {
		board := kind.PostOwnsColumns(post.ContentKind)
		if board && needsModeration {
			selection.Fields = append(selection.Fields, "framingKind")
			needsModeration = false
		}
		framing := board && selectedFraming
		policy = policy || selectedPolicy && (post.ContentKind == "form" || framing)
		content = content || framing || kind.PostContentProjection(post.ContentKind) != kind.ContentNone
	}
	if policy {
		selection.Fields = append(selection.Fields, "responsePolicy")
	}
	if fields.Content && content {
		selection.Fields = append(append(selection.Fields, "content"), fields.DocumentFields...)
	}
	return selection
}

func (s *PostService) readPages(ctx context.Context, result *PostReadResult, requests []PostReadRequest, children map[string][]PostSelection, fields PostReadFields) error {
	for len(requests) > 0 {
		for i := range requests {
			requests[i].Fields = fields
		}
		pages, err := s.Repository.ReadPosts(ctx, VerdictActor(ctx), requests)
		if err != nil {
			return err
		}
		requests, children, err = result.collectPages(pages, requests, children)
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *PostReadResult) collectPages(pages []PostPage, requests []PostReadRequest, children map[string][]PostSelection) ([]PostReadRequest, map[string][]PostSelection, error) {
	next := []PostReadRequest{}
	nextChildren := map[string][]PostSelection{}
	for i := range pages {
		if err := r.addPage(&pages[i], requests[i]); err != nil {
			return nil, nil, err
		}
		for _, post := range pages[i].Rows {
			var err error
			next, err = appendResponseRequests(next, nextChildren, post.ID, post.ContentKind, children[requests[i].Key])
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return next, nextChildren, nil
}

func appendResponseRequests(requests []PostReadRequest, children map[string][]PostSelection, parent uuid.UUID, postKind string, selections []PostSelection) ([]PostReadRequest, error) {
	for _, selection := range selections {
		f := selection.Filter
		f.Parent = &parent
		channel := f.Channel.ForPost(postKind)
		// The effective default retains the pre-034 cursor encoding, even when requested explicitly.
		if channel == PostResponseChannel("").ForPost(postKind) {
			f.Channel = ""
		}
		key := parent.String() + "/" + selection.Key
		if _, exists := children[key]; !exists {
			child, err := newPostReadRequest(key, f, selection.First, selection.After)
			if err != nil {
				return nil, err
			}
			child.ResponseChannel = channel
			requests = append(requests, child)
		}
		children[key] = append(children[key], selection.Children...)
	}
	return requests, nil
}

func (r *PostReadResult) addPage(page *PostPage, req PostReadRequest) error {
	if !page.Readable && req.Parent != nil {
		return domain.ErrForbidden
	}
	page.HasNext, page.HasPrevious = len(page.Rows) > req.First, req.After.ID != uuid.Nil
	if page.HasNext {
		page.Rows = page.Rows[:req.First]
	}
	page.Headers = r.Headers
	if req.Key == "root" {
		r.Page = page
	} else if page.Parent != nil {
		if cards := r.cardPages[*page.Parent]; cards != nil {
			cards[req.Key] = page
		}
		if parent := r.Posts[*page.Parent]; parent != nil {
			if parent.Responses == nil {
				parent.Responses = map[string]*PostPage{}
			}
			parent.Responses[req.Key] = page
		}
	}
	for i, post := range page.Rows {
		page.Rows[i] = r.rememberPost(post)
		for j, task := range post.BoardTasks {
			if task.ReferenceOnly {
				continue
			}
			post.BoardTasks[j] = r.rememberPost(task)
		}
		cursor, err := (PostCursor{ID: post.ID, SortOrder: post.SortOrder, CreatedAt: post.CreatedAt, LastMessageAt: post.Activity, Filter: req.Fingerprint}).Encode()
		if err != nil {
			return err
		}
		page.Cursors = append(page.Cursors, cursor)
	}
	return nil
}

// A task can also appear in a responses page. Both selections can contribute a verdict for the same post.
func (r *PostReadResult) rememberPost(post *PostDocument) *PostDocument {
	if existing := r.Posts[post.ID]; existing != nil {
		existing.Privileges = append(existing.Privileges, post.Privileges...)
		slices.Sort(existing.Privileges)
		existing.Privileges = slices.Compact(existing.Privileges)
		if len(existing.Events) == 0 {
			existing.Events = post.Events
		}
		return existing
	}
	r.Posts[post.ID] = post
	return post
}

func (s *PostService) loadHeaders(ctx context.Context, result *PostReadResult, fields PostReadFields) error {
	ids := postHeaderIDs(result)
	ids = documentActors(result.Headers, ids, slices.Contains(fields.DocumentFields, "createdBy"), fields.Issuers)
	if len(ids) > 0 {
		headers, err := s.postHeaders(ctx, ids, fields)
		if err != nil {
			return err
		}
		for id, h := range headers {
			if result.Headers[id] == nil || h.Details.IsActor {
				result.Headers.Place(id, h)
			}
		}
	}
	for id, p := range result.Posts {
		if h := result.Headers[id]; h != nil {
			h.Post = p
		}
	}
	return nil
}

// faceSelection is what the post faces answer beyond the read's own columns; a selected parentPost faces the parent's id.
func (f PostReadFields) faceSelection() SpaceSelection {
	selection := SpaceSelection{PostFields: f, Fields: f.NestedFaceFields()}
	if f.Reactions {
		selection.Fields = append(selection.Fields, "reactions")
	}
	if slices.Contains(f.Selected, "parentPost") {
		selection.Fields = append(selection.Fields, "parentPost")
	}
	return selection
}

func (s *PostService) postHeaders(ctx context.Context, ids []uuid.UUID, fields PostReadFields) (BootDocument, error) {
	if s.Boot.Reader == nil {
		return nil, domain.ErrUnavailable
	}
	selection := SpaceSelection{Fields: []string{"handle", "url", "about", "tags"}, Parents: true}
	if fields.HeaderSelection != nil {
		selection = *fields.HeaderSelection
	}
	selection.PostFields = fields
	selection.PostFields.Tasks, selection.PostFields.Columns = false, false // already served by ReadPosts
	query := SubtreeQuery{IDs: ids, Selection: selection}
	if fields.Reactors || fields.Issuers || slices.Contains(fields.DocumentFields, "createdBy") {
		query.Actors = ids
	}
	page, err := s.Boot.Reader.Repository.ReadSubtreePage(ctx, query, nil, nil, len(ids))
	if err != nil {
		return nil, err
	}
	return page.Headers, nil
}

func postHeaderIDs(result *PostReadResult) []uuid.UUID {
	wanted := make(map[uuid.UUID]struct{}, len(result.Posts))
	add := func(id uuid.UUID, actor bool) {
		if id != uuid.Nil && (result.Headers[id] == nil || actor && result.Headers.Actor(id) == nil) {
			wanted[id] = struct{}{}
		}
	}
	for _, p := range result.Posts {
		add(p.ID, false)
		add(p.Space, false)
		add(p.Parent, false)
		add(p.ContentDocument, false)
		for _, actor := range p.Reactions.Actors {
			add(actor.Actor, true)
		}
	}
	ids := make([]uuid.UUID, 0, len(wanted))
	for id := range wanted {
		ids = append(ids, id)
	}
	return ids
}

func newPostReadRequest(key string, f PostFilter, first int, after *string) (PostReadRequest, error) {
	if first < 0 || first > 100 || !slices.Contains([]string{"MANUAL", "NEWEST", "OLDEST", "MOST_ACTIVE"}, f.Order) || f.ID == nil && f.Parent == nil {
		return PostReadRequest{}, domain.ErrInvalid
	}
	cursor, fingerprint, err := f.cursor(after)
	return PostReadRequest{PostFilter: f, Key: key, First: first, After: cursor, Fingerprint: fingerprint}, err
}

func (s *PostService) decodeCardColumns(headers BootDocument) error {
	posts := map[uuid.UUID]*PostDocument{}
	for id, header := range headers {
		if header.PostExtras != nil && header.PostExtras.BoardColumns != nil {
			posts[id] = header.PostExtras
		}
	}
	return s.decodeTaskColumns(posts)
}
