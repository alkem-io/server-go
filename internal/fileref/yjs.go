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
		if !ok || element.Get("isDeleted") == true {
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
					folder.Delete(yjs.Number(index), 1)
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
		changedAttrs := false
		for _, key := range attrs.Keys() {
			if key != "link" && !strings.HasPrefix(key, "link--") {
				continue
			}
			link, _ := attrs.GetOr(key).(yjs.Object)
			href, _ := link.GetOr("href").(string)
			if next := Text(href, origin, visit); next != href {
				attrs, link = attrs.ShallowClone(), link.ShallowClone()
				link.Set("href", next)
				attrs.Set(key, link)
				changedAttrs = true
			}
		}
		if changedAttrs || updated != value {
			node.Delete(index, yjs.Number(len(utf16.Encode([]rune(value)))))
			node.Insert(index, updated, attrs)
		}
		index += yjs.Number(len(utf16.Encode([]rune(updated))))
	}
}

// Snapshot reads either checkpoint codec, then rewrites only the visited values.
// When the locators stay the same the exact saved bytes are kept.
func Snapshot(data []byte, kind, origin string, place func([]uuid.UUID) (map[uuid.UUID]uuid.UUID, error)) ([]byte, error) {
	doc := yjs.NewDoc("file-references")
	defer func() { doc.Destroy() }()
	encode := yjs.EncodeStateAsUpdateV2
	if v2 := yjs.ApplyUpdateV2(doc, data, nil); v2 != nil {
		doc.Destroy()
		doc = yjs.NewDoc("file-references")
		if v1 := yjs.ApplyUpdate(doc, data, nil); v1 != nil {
			return nil, errors.Join(v2, v1)
		}
		encode = yjs.EncodeStateAsUpdate
	}
	ids := IDs(func(visit func(uuid.UUID) uuid.UUID) { Yjs(doc, kind, origin, visit) })
	copies, err := place(ids)
	if err != nil {
		return nil, err
	}
	changed := false
	for old, placed := range copies {
		changed = changed || old != placed
	}
	if !changed {
		return data, nil
	}
	Yjs(doc, kind, origin, Mapped(copies))
	return encode(doc, nil)
}

// ValidateSnapshot checks a trusted checkpoint without granting a service actor source READ.
func ValidateSnapshot(data []byte, kind, origin string, owned []uuid.UUID) error {
	holds := make(map[uuid.UUID]bool, len(owned))
	for _, id := range owned {
		holds[id] = true
	}
	_, err := Snapshot(data, kind, origin, func(ids []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
		for _, id := range ids {
			if !holds[id] {
				return nil, &UnavailableReference{ID: id}
			}
		}
		return nil, nil
	})
	return err
}
