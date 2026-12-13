package fileref

import (
	"errors"
	"slices"
	"strings"
	"unicode/utf16"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
)

// Yjs walks live locator fields. Whiteboard keys belong to scene elements and stay in place.
func Yjs(doc *yjs.Doc, kind, origin string, visit func(uuid.UUID) uuid.UUID) {
	doc.Transact(func(*yjs.Transaction) {
		if kind == "" || kind == "excalidraw" {
			boardFiles(doc, origin, visit)
		}
		if kind == "" || kind == "richtext" {
			memoFiles(doc.GetXMLFragment("default"), origin, visit)
		}
	}, nil)
}

func assetText(value any, origin string, visit func(uuid.UUID) uuid.UUID) (string, bool) {
	raw, _ := value.(string)
	if locator, ok := ParseAsset(raw, origin); ok {
		if id := visit(locator.ID); id != locator.ID {
			return locator.Replace(id), true
		}
	}
	return raw, false
}

func boardFiles(doc *yjs.Doc, origin string, visit func(uuid.UUID) uuid.UUID) {
	files := doc.GetMap("files")
	entries := files.Entries()
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var removed []string
	for _, key := range keys {
		value, changed := assetText(entries[key], origin, visit)
		switch {
		case !changed:
		case value == "":
			files.Delete(key)
			removed = append(removed, key)
		default:
			files.Set(key, value)
		}
	}
	elements := doc.GetMap("elements")
	for key, raw := range elements.Entries() {
		element, ok := raw.(*yjs.YMap)
		if !ok {
			continue
		}
		if deleted, _ := element.Get("isDeleted").(bool); deleted {
			continue
		}
		if fileKey, _ := element.Get("fileId").(string); slices.Contains(removed, fileKey) {
			elements.Delete(key)
			continue
		}
		for _, field := range []string{"link", "text", "originalText"} {
			raw, _ := element.Get(field).(string)
			if updated := Text(raw, origin, visit); updated != raw {
				element.Set(field, updated)
			}
		}
	}
}

func memoFiles(folder *yjs.YXmlFragment, origin string, visit func(uuid.UUID) uuid.UUID) {
	for index, child := range slices.Backward(folder.ToArray()) {
		switch node := child.(type) {
		case *yjs.YXmlElement:
			if node.NodeName == "image" || node.NodeName == "iframe" {
				value, changed := assetText(node.GetAttribute("src"), origin, visit)
				switch {
				case changed && value == "":
					folder.Delete(index, 1)
					continue
				case changed:
					node.SetAttribute("src", value)
				}
			}
			memoFiles(&node.YXmlFragment, origin, visit)
		case *yjs.YXmlText:
			memoTextFiles(node, origin, visit)
		}
	}
}

func memoTextFiles(node *yjs.YXmlText, origin string, visit func(uuid.UUID) uuid.UUID) {
	var index yjs.Number
	for _, op := range node.ToDelta(nil, nil, nil) {
		if op.GetKind() != yjs.EventOperatorInsertText {
			index++
			continue
		}
		value := op.InsertText
		updated := Text(value, origin, visit)
		attrs := op.Attributes
		var changes yjs.Object
		for _, key := range attrs.Keys() {
			if key != "link" && !strings.HasPrefix(key, "link--") {
				continue
			}
			link, _ := attrs.GetOr(key).(yjs.Object)
			href, _ := link.GetOr("href").(string)
			if next := Text(href, origin, visit); next != href {
				link = link.ShallowClone()
				link.Set("href", next)
				changes.Set(key, link)
			}
		}
		width := len(utf16.Encode([]rune(value)))
		if updated != value {
			attrs = attrs.ShallowClone()
			for _, key := range changes.Keys() {
				attrs.Set(key, changes.GetOr(key))
			}
			node.Delete(index, width)
			node.Insert(index, updated, attrs)
			width = len(utf16.Encode([]rune(updated)))
		} else if len(changes.Keys()) != 0 {
			node.Format(index, width, changes)
		}
		index += width
	}
}

// Snapshot separates decoding and rewriting from the caller's file admission.
type Snapshot struct {
	data         []byte
	doc          *yjs.Doc
	kind, origin string
	v2           bool
}

func OpenSnapshot(data []byte, kind, origin string) (*Snapshot, error) {
	doc := yjs.NewDoc("file-references")
	if v2 := yjs.ApplyUpdateV2(doc, data, nil); v2 != nil {
		doc.Destroy()
		doc = yjs.NewDoc("file-references")
		if v1 := yjs.ApplyUpdate(doc, data, nil); v1 != nil {
			doc.Destroy()
			return nil, errors.Join(v2, v1)
		}
		return &Snapshot{data: data, doc: doc, kind: kind, origin: origin}, nil
	}
	return &Snapshot{data: data, doc: doc, kind: kind, origin: origin, v2: true}, nil
}

func (s *Snapshot) Close() { s.doc.Destroy() }

func (s *Snapshot) Files() []uuid.UUID {
	return IDs(func(visit func(uuid.UUID) uuid.UUID) { Yjs(s.doc, s.kind, s.origin, visit) })
}

// Rewrite keeps the original bytes when no locator has changed.
func (s *Snapshot) Rewrite(copies map[uuid.UUID]uuid.UUID) ([]byte, error) {
	for old, placed := range copies {
		if old == placed {
			continue
		}
		Yjs(s.doc, s.kind, s.origin, Mapped(copies))
		if s.v2 {
			return yjs.EncodeStateAsUpdateV2(s.doc, nil)
		}
		return yjs.EncodeStateAsUpdate(s.doc, nil)
	}
	return s.data, nil
}

// ValidateSnapshot checks a trusted checkpoint without granting a service actor source READ.
func ValidateSnapshot(data []byte, kind, origin string, owned []uuid.UUID) error {
	snapshot, err := OpenSnapshot(data, kind, origin)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	holds := make(map[uuid.UUID]bool, len(owned))
	for _, id := range owned {
		holds[id] = true
	}
	for _, id := range snapshot.Files() {
		if !holds[id] {
			return &UnavailableReference{ID: id}
		}
	}
	return nil
}
