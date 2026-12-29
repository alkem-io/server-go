package reporting

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

// fact holds the payload fields reporting reads; every other field is ignored.
type fact struct {
	Reporting        *Snapshot           `json:"reporting"`
	ActorFacts       map[uuid.UUID]Actor `json:"actor_facts"`
	OptionAdded      bool                `json:"option_added"`
	Authoring        *bool
	Kind, Operation  string
	FramingKind      string `json:"framing_kind"`
	Origin           string
	Roles            []string
	Attribution      struct{ Member, Effective uuid.UUID }
	Refs             struct{ Actors []uuid.UUID }
	ResourceID       uuid.UUID   `json:"resource_id"`
	ResourceType     string      `json:"resource_type"`
	SubjectID        uuid.UUID   `json:"subject_id"`
	ScopeID          uuid.UUID   `json:"scope_id"`
	RootSpaceID      uuid.UUID   `json:"root_space_id"`
	PostID           uuid.UUID   `json:"post_id"`
	ParentType       string      `json:"parent_type"`
	ParentSetKind    string      `json:"parent_set_kind"`
	ParentVisibility string      `json:"parent_visibility"`
	RoomID           uuid.UUID   `json:"room_id"`
	DocumentID       uuid.UUID   `json:"document_id"`
	ActorID          uuid.UUID   `json:"actor_id"`
	WriteActors      []uuid.UUID `json:"write_actors"`
	ReadonlyActors   []uuid.UUID `json:"readonly_actors"`
	subject, space   uuid.UUID   // the entity whose chain is read; the space the fact names (the chain decides it otherwise)
	actors           []uuid.UUID // the author, or a window's actors
}

type document struct {
	key  string // the Elasticsearch document id, equal to eventId
	body map[string]any
}

type rows struct {
	chain  []Node
	actors map[uuid.UUID]Actor
	docs   []Document
	links  []Link
}

var errField = errors.New("a field reporting needs is missing or malformed")

// decode reads a fact; reportable is false for template content and for a fact that fails its kind's condition.
func decode(msg app.OutboxMessage) (f fact, reportable bool, err error) {
	if err = json.Unmarshal(msg.Payload, &f); err != nil || f.Authoring == nil {
		return f, false, fmt.Errorf("decode %s: %w", msg.Kind, errors.Join(err, errField))
	}
	required := f.ids(msg.Kind)
	if required == nil {
		return f, false, fmt.Errorf("decode %s: not a reported kind", msg.Kind)
	}
	if *f.Authoring || !f.reportable(msg.Kind) {
		return f, false, nil
	}
	if slices.Contains(required, uuid.Nil) {
		return f, false, fmt.Errorf("decode %s: %w", msg.Kind, errField)
	}
	return f, true, nil
}

// ids sets the subject, the named space and the actors, and returns the ids a document cannot do without.
func (f *fact) ids(eventKind string) []uuid.UUID {
	author := uuid.Nil
	if len(f.Refs.Actors) > 0 {
		author = f.Refs.Actors[0]
	}
	switch eventKind {
	case "member.joined.v1":
		f.subject, f.space, f.actors = f.ResourceID, f.RootSpaceID, []uuid.UUID{f.Attribution.Member}
	case "activity.subspace.created.v1", "activity.calendar.event.created.v1":
		f.subject, f.space, f.actors = f.SubjectID, f.ScopeID, []uuid.UUID{f.Attribution.Effective}
	case kind.SpaceContentEdited, kind.OfficeCreated, kind.OfficeReplaced, kind.GalleryImageAdded:
		f.subject, f.actors = f.SubjectID, []uuid.UUID{f.Attribution.Effective}
		return append([]uuid.UUID{f.subject}, f.actors...)
	case "post.published.v1", "post.response.created.v1":
		f.subject, f.space, f.actors = f.PostID, f.RootSpaceID, []uuid.UUID{author}
	case "post.poll_voted.v1", "post.poll_edited.v1":
		f.subject, f.actors = f.PostID, []uuid.UUID{f.Attribution.Effective}
		return append([]uuid.UUID{f.subject}, f.actors...)
	case "chat.message.changed.v1":
		f.subject, f.actors = f.RoomID, []uuid.UUID{f.Attribution.Effective}
		return append([]uuid.UUID{f.subject}, f.actors...)
	case "document.opened.v1":
		f.subject, f.actors = f.DocumentID, []uuid.UUID{f.ActorID}
		return append([]uuid.UUID{f.subject}, f.actors...)
	case "document.edited.v1", "document.viewed.v1":
		f.subject, f.actors = f.DocumentID, slices.Concat(f.WriteActors, f.ReadonlyActors)
		return []uuid.UUID{f.subject}
	default:
		return nil
	}
	return append([]uuid.UUID{f.subject, f.space}, f.actors...)
}

// reportable is the kind's condition that needs no read (spec "Shipped legacy types").
func (f *fact) reportable(kind string) bool {
	switch kind {
	case "member.joined.v1":
		return f.ResourceType == "space" && slices.Contains(f.Roles, "member")
	case "activity.calendar.event.created.v1":
		return f.ParentSetKind == "space"
	case "post.published.v1":
		return f.ParentType == "space" && f.ParentSetKind == "space" && f.Kind != "event"
	case "post.response.created.v1":
		return f.ParentSetKind == "space" && (f.ParentVisibility == "published" || f.Kind == "form_response")
	case "post.poll_edited.v1":
		return f.OptionAdded
	case "chat.message.changed.v1":
		return f.Operation == "sent"
	}
	return true
}

// mapFact builds the legacy documents of a reportable fact; built is false when a gone subject, link or content document
// decides the type, the space or a gate. A gone subject whose fact names the space decides only names: they are empty.
func mapFact(msg app.OutboxMessage, f fact, r rows, env string, now time.Time) (out []document, built bool) {
	if len(r.chain) == 0 {
		if f.space == uuid.Nil {
			return nil, false
		}
		r.chain = make([]Node, 2) // the subject and a form response's parent, both nameless
	}
	node, outbox := r.chain[0], strconv.FormatInt(msg.ID, 10)
	add := func(typ string, id uuid.UUID, name string, space uuid.UUID, key, suffix string) map[string]any {
		eventID := "phoenix:" + env + ":" + key + ":" + typ + suffix
		body := map[string]any{"type": typ, "id": id, "name": name, "space": space, "@timestamp": now.UTC().Format(time.RFC3339Nano),
			"environment": env, "eventId": eventID, "schemaVersion": 1, "source": "phoenix"}
		out = append(out, document{eventID, body})
		return body
	}
	single := func(typ string, id uuid.UUID, name string, space uuid.UUID, key string) {
		if typ != "" {
			authorFields(add(typ, id, name, space, key, ""), f.actors[0], r.actors)
		}
	}
	_, _, inSpace, l0 := place(r.chain)
	switch msg.Kind {
	case "member.joined.v1":
		single(map[bool]string{true: "SPACE_JOINED", false: "SUBSPACE_JOINED"}[f.ResourceID == f.RootSpaceID], f.ResourceID, node.Name, f.space, outbox)
	case "activity.subspace.created.v1":
		single("SUBSPACE_CREATED", f.SubjectID, node.Name, f.space, outbox)
	case "activity.calendar.event.created.v1":
		single("CALENDAR_EVENT_CREATED", f.SubjectID, node.Name, f.space, outbox)
	case "post.published.v1": // keyed on the callout: a re-publication is refused as already written
		single("CALLOUT_CREATED", f.PostID, node.Handle, f.space, f.PostID.String())
		framing := f.Kind
		if f.Kind == "task_board" {
			single("TASK_BOARD_CREATED", f.PostID, node.Handle, f.space, f.PostID.String())
			framing = f.FramingKind
		}
		specialist := map[string][2]string{"poll": {"CALLOUT_POLL_CREATED", node.PollQuestion},
			"form": {"CALLOUT_FORM_CREATED", cmp.Or(node.FormTitle, node.Handle)}}[framing]
		single(specialist[0], f.PostID, specialist[1], f.space, f.PostID.String())
	case "post.response.created.v1":
		typ, id, name, ok := response(f, r)
		single(typ, id, name, f.space, outbox)
		return out, ok
	case "post.poll_voted.v1", "post.poll_edited.v1":
		poll := map[string]bool{"poll": true, "task_board": node.PollQuestion != ""}[node.PostKind]
		typ := map[string]string{"post.poll_voted.v1": "POLL_VOTE_CONTRIBUTION", "post.poll_edited.v1": "POLL_RESPONSE_ADDED_CONTRIBUTION"}[msg.Kind]
		single(map[bool]string{true: typ}[inSpace && l0 != uuid.Nil && poll], f.PostID, node.PollQuestion, l0, outbox)
	case "chat.message.changed.v1":
		typ, id, name := comment(r.chain)
		single(typ, id, name, l0, outbox)
	case kind.SpaceContentEdited, kind.OfficeCreated, kind.OfficeReplaced, kind.GalleryImageAdded:
		typ, name, space := contentChange(msg.Kind, f, r.chain)
		single(typ, f.SubjectID, name, space, outbox)
	default:
		window(msg.Kind, f, r, inSpace, func(typ, name, suffix string) map[string]any { return add(typ, f.DocumentID, name, l0, outbox, suffix) })
	}
	return out, true
}

func contentChange(eventKind string, f fact, chain []Node) (typ, name string, space uuid.UUID) {
	node := chain[0]
	if eventKind == kind.SpaceContentEdited {
		return "SPACE_CONTENT_EDITED", node.Name, node.ID
	}
	owner, top, inSpace, root := place(chain)
	if !inSpace {
		return "", "", uuid.Nil
	}
	switch {
	case eventKind == kind.GalleryImageAdded && owner == top:
		name = "Media Gallery"
		if node.Name != "" {
			name += " of " + node.Name
		}
		return "MEDIA_GALLERY_CONTRIBUTION", name, root
	case eventKind == kind.OfficeReplaced && owner == 1:
		return "COLLABORA_DOCUMENT_REPLACED", node.Name, root
	case eventKind == kind.OfficeCreated && owner == 1 && owner != top:
		if f.Origin == kind.OfficeOriginUploaded {
			return "COLLABORA_DOCUMENT_UPLOADED", node.Name, root
		}
		if f.Origin == kind.OfficeOriginCreated && chain[top].State == "published" {
			return "COLLABORA_DOCUMENT_CREATED", node.Name, root
		}
	}
	return "", "", uuid.Nil
}

// response picks a response's type, id and name; ok is false when its link or content document is gone.
func response(f fact, r rows) (typ string, id uuid.UUID, name string, ok bool) {
	node := r.chain[0]
	switch {
	case f.Kind == "text" || f.Kind == "task":
		return map[string]string{"text": "CALLOUT_POST_CREATED", "task": "TASK_CREATED"}[f.Kind], f.PostID, node.Name, true
	case f.Kind == "link" && len(r.links) > 0:
		return "CALLOUT_LINK_CREATED", r.links[0].ID, r.links[0].Title, true
	case f.Kind == "document" && len(r.docs) > 0:
		content := r.docs[0]
		typ = map[string]string{"excalidraw": "CALLOUT_WHITEBOARD_CREATED", "richtext": "CALLOUT_MEMO_CREATED"}[content.DocType]
		return typ, content.ID, cmp.Or(content.Handle, node.Handle), true
	case f.Kind == "form_response" && len(r.chain) > 1:
		parent := r.chain[1]
		return "FORM_RESPONSE_SUBMITTED", f.PostID, cmp.Or(parent.FormTitle, parent.Handle), true
	}
	return "", uuid.Nil, "", f.Kind != "link" && f.Kind != "document"
}

// ChatRoom says whether a room can supply a reportable comment or update.
func ChatRoom(roomKind, ownerType, parentType string) bool {
	return roomKind == "comments" && ownerType == "post" && (parentType == "post" || parentType == "space") ||
		roomKind == "updates" && ownerType == "space"
}

// comment picks a room message's type by the room's kind and owner; direct and group rooms have none, and neither has
// a calendar event's room: legacy only notifies on a calendar event comment.
func comment(chain []Node) (string, uuid.UUID, string) {
	room := chain[0]
	owner, top, inSpace, _ := place(chain)
	switch {
	case room.RoomKind == "updates" && len(chain) > 1 && chain[1].EntityType == "space":
		return "UPDATE_CREATED", room.ID, ""
	case room.RoomKind != "comments" || !inSpace || chain[top].PostKind == "event" || owner == top && chain[top].State != "published":
		return "", uuid.Nil, ""
	case owner == top:
		return "CALLOUT_COMMENT_CREATED", chain[top].ID, chain[top].Handle
	case chain[owner].PostKind == "task":
		return "TASK_COMMENT_CREATED", chain[owner].ID, chain[owner].Name
	}
	return "CALLOUT_POST_COMMENT_CREATED", chain[owner].ID, chain[owner].Name
}

// window maps a document's open and contribution-window facts: office windows aggregate, whiteboard and memo windows
// write one document per write actor and only when edited.
func window(kind string, f fact, r rows, inSpace bool, add func(typ, name, suffix string) map[string]any) {
	node := r.chain[0]
	perActor := map[string]string{"excalidraw": "WHITEBOARD_CONTRIBUTION", "richtext": "MEMO_CONTRIBUTION"}[node.DocType]
	switch {
	case !inSpace:
	case kind == "document.opened.v1":
		authorFields(add("COLLABORA_DOCUMENT_OPENED", cmp.Or(node.Name, f.DocumentID.String()), ""), f.ActorID, r.actors)
	case perActor == "":
		typ := map[string]string{"document.edited.v1": "OFFICE_DOCUMENT_CONTRIBUTION", "document.viewed.v1": "OFFICE_DOCUMENT_VIEW"}[kind]
		officeFields(add(typ, node.Name, ""), f.WriteActors, f.ReadonlyActors, r.actors)
	case kind == "document.edited.v1":
		for _, actor := range f.WriteActors {
			authorFields(add(perActor, node.Name, ":"+actor.String()), actor, r.actors)
		}
	}
}

// place finds the owning (first) and top-most (last) post of a chain, whether that top post sits directly in a space
// (a knowledge base or a template fails this), and the L0 (the last space).
func place(chain []Node) (owner, top int, inSpace bool, l0 uuid.UUID) {
	owner, top = -1, -1
	for i, node := range chain {
		switch node.EntityType {
		case "post":
			if owner < 0 {
				owner = i
			}
			top = i
		case "space":
			l0 = node.ID
		}
	}
	return owner, top, top >= 0 && top+1 < len(chain) && chain[top+1].EntityType == "space", l0
}
