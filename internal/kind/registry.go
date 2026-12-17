package kind

import (
	"fmt"
	"sort"
)

var (
	postHandlers = map[string]PostHandler{}
	attrHandlers = map[string]AttributeHandler{}
)

type Mirror struct {
	PostKinds      []PostKind
	AttributeTypes []AttributeType
	EntityTypes    []string
}

func GeneratedMirror() Mirror {
	return Mirror{PostKinds: PostKinds, AttributeTypes: AttributeTypes, EntityTypes: EntityTypes}
}

// RegisterPost binds a post kind's handler under the kind (no post_kind.handler column).
func RegisterPost(name string, h PostHandler) {
	if _, dup := postHandlers[name]; dup {
		panic("kind: duplicate post handler " + name)
	}
	postHandlers[name] = h
}

// RegisterAttribute binds a handler name (attribute_type.options.handler).
func RegisterAttribute(name string, h AttributeHandler) {
	if _, dup := attrHandlers[name]; dup {
		panic("kind: duplicate attribute handler " + name)
	}
	attrHandlers[name] = h
}

// Post returns the handler registered under a post kind, or Default.
func Post(k string) PostHandler {
	if h, ok := postHandlers[k]; ok {
		return h
	}
	return Default{}
}

// Attribute returns the handler for a registry row, or DefaultAttribute.
func Attribute(namespace, name string) AttributeHandler {
	for _, a := range AttributeTypes {
		if a.Namespace == namespace && a.Name == name {
			if a.Handler == "" {
				return DefaultAttribute{}
			}
			if h, ok := attrHandlers[a.Handler]; ok {
				return h
			}
		}
	}
	return DefaultAttribute{}
}

// Verify fails when a registry row names a handler that is not registered.
// Called at startup (fail-fast).
func Verify(mirror Mirror) error {
	var missing []string
	for _, pk := range mirror.PostKinds {
		if pk.Handler == "" {
			continue
		}
		if _, ok := postHandlers[pk.Handler]; !ok {
			missing = append(missing, "post_kind "+pk.Kind+" → "+pk.Handler)
		}
	}
	for _, a := range mirror.AttributeTypes {
		if a.Handler == "" {
			continue
		}
		if !registeredAttributeHandler(a) {
			missing = append(missing, "attribute_type "+a.Namespace+"."+a.Name+" → "+a.Handler)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		return fmt.Errorf("kind registry: unregistered handlers %v", missing)
	}
	return nil
}

func registeredAttributeHandler(a AttributeType) bool {
	if a.Kind == "message" {
		_, ok := messageHandlers[a.Handler]
		return ok
	}
	_, ok := attrHandlers[a.Handler]
	return ok
}

// ContentProjection identifies the typed content this kind's reader can fill.
type ContentProjection uint8

const (
	ContentNone ContentProjection = iota
	ContentLink
	ContentGallery
	ContentPoll
	ContentDocument
	ContentContributors
	ContentForm
	ContentFormAnswers
	ContentEvent
	ContentSpaces
)

func PostContentProjection(name string) ContentProjection {
	switch name {
	case "link", "cta":
		return ContentLink
	case "gallery":
		return ContentGallery
	case "poll":
		return ContentPoll
	case "document":
		return ContentDocument
	case "contributors":
		return ContentContributors
	case "form":
		return ContentForm
	case "form_response":
		return ContentFormAnswers
	case "event":
		return ContentEvent
	case "spaces":
		return ContentSpaces
	default:
		return ContentNone
	}
}

// TemplateApplyHandlers binds the two executable apply behaviors to catalogue kinds.
// An unsupported kind has no apply handler.
type TemplateApplyHandlers[T any] struct {
	Section, Flow T
}

func (h TemplateApplyHandlers[T]) For(name string) T {
	return map[string]T{"guidelines": h.Section, "space": h.Flow}[name]
}

// PostFramingCanClear reports whether a space post permits clearing its framing.
func PostFramingCanClear(name string) bool {
	switch name {
	case "form", "spaces", "task_board", "event":
		return false
	default:
		return true
	}
}

// PostFixedResponse returns the mandatory response kind for a form or task board.
func PostFixedResponse(name string) string {
	switch name {
	case "form":
		return "form_response"
	case "task_board":
		return "task"
	default:
		return ""
	}
}

// TemplateFraming describes what the template-body editor can supply for a kind.
type TemplateFraming struct {
	Replaceable                  bool
	Document, Poll, Gallery, CTA bool
}

func PostTemplateFraming(name string, poll, gallery, cta bool) (TemplateFraming, bool) {
	content := PostContentProjection(name)
	framing := TemplateFraming{
		Replaceable: content != ContentEvent && !PostOwnsColumns(name),
		Document:    content == ContentDocument,
		Poll:        content == ContentPoll,
		Gallery:     content == ContentGallery,
		CTA:         name == "cta",
	}
	return framing, (!poll || framing.Poll) && (!gallery || framing.Gallery) && (!cta || framing.CTA)
}

func TemplateResponseAllowed(framing string, response *string) bool {
	if fixed := PostFixedResponse(framing); fixed != "" {
		return response != nil && *response == fixed
	}
	if response == nil {
		return true
	}
	switch *response {
	case "text", "link", "document":
		return true
	default:
		return false
	}
}

// PollMinOptions is the minimum for a newly authored or edited poll.
const PollMinOptions = 2

// PostOwnsColumns identifies a post that owns the stage choice set for its children.
func PostOwnsColumns(name string) bool { return name == "task_board" }

// ContentDocumentSlot is the cardinality of a post's content-document slot.
type ContentDocumentSlot uint8

const (
	NoContentDocument ContentDocumentSlot = iota
	OptionalContentDocument
	RequiredContentDocument
)

var postDocumentSlots = [...]struct {
	kind string
	slot ContentDocumentSlot
}{{"document", RequiredContentDocument}, {"task_board", OptionalContentDocument}}

func PostContentDocumentSlot(name string) ContentDocumentSlot {
	for _, definition := range postDocumentSlots {
		if definition.kind == name {
			return definition.slot
		}
	}
	return NoContentDocument
}

func PostContentDocumentKinds(allowOptional bool) []string {
	kinds := make([]string, 0, len(postDocumentSlots))
	for _, definition := range postDocumentSlots {
		if definition.slot == RequiredContentDocument || allowOptional {
			kinds = append(kinds, definition.kind)
		}
	}
	return kinds
}
