package service

import (
	"strings"
	"time"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/whiteboard"
)

// Match the fork's sceneImport: never reuse an element, group or logical asset key from either scene.
func stageWhiteboardImport(doc *ycrdt.Doc, scene whiteboard.SceneImport) WhiteboardEditResult {
	invalid := WhiteboardEditResult{Outcome: "invalid"}
	validated, keys, valid := whiteboard.DecodeImportElements(scene.Elements)
	if !valid || scene.TargetFileIDs == nil || len(keys) != len(scene.TargetFileIDs) {
		return invalid
	}
	for key := range keys {
		if scene.TargetFileIDs[key] == uuid.Nil {
			return invalid
		}
	}
	elements, files := doc.GetMap("elements"), doc.GetMap("files")
	occupied, last, ok := importDestination(elements, files)
	if !ok {
		return invalid
	}
	for _, element := range validated {
		occupyImportKeys(occupied, whiteboard.ElementString(element, "id"), element.GetOr("groupIds"), element.GetOr("fileId"))
	}
	remap := importRemaps(validated, occupied)
	added := make([]WhiteboardElementID, 0, len(remap.elements))
	updated := time.Now().UnixMilli()
	doc.Transact(func(*ycrdt.Transaction) {
		for old, fresh := range remap.files {
			files.Set(fresh, scene.TargetFileIDs[old].String())
		}
		for _, source := range validated {
			if whiteboard.ElementDeleted(source) {
				continue
			}
			last = nextSceneIndex(last)
			id, inserted := remap.element(source, last, updated)
			elements.Set(id, inserted)
			added = append(added, WhiteboardElementID(id))
		}
	}, nil)
	return WhiteboardEditResult{Outcome: WhiteboardEditSuccess, AddedElementIDs: added,
		Summary: []WhiteboardOperationResult{{Op: "importScene", ElementIDs: added}}}
}

func importDestination(elements, files *ycrdt.YMap) (map[string]bool, string, bool) {
	occupied := make(map[string]bool)
	last := ""
	for key, value := range elements.Entries() {
		element, ok := value.(*ycrdt.YMap)
		if !ok {
			return nil, "", false
		}
		index, _ := element.Get("index").(string)
		if !whiteboard.ValidOrderKey(index) {
			return nil, "", false
		}
		last = max(last, index)
		occupyImportKeys(occupied, key, element.Get("groupIds"), element.Get("fileId"))
	}
	for key, value := range files.Entries() {
		locator, ok := value.(string)
		if !ok || strings.TrimSpace(locator) == "" || len(locator) > 2048 || strings.HasPrefix(strings.ToLower(strings.TrimSpace(locator)), "data:") {
			return nil, "", false
		}
		occupied[key] = true
	}
	return occupied, last, true
}

func occupyImportKeys(occupied map[string]bool, key string, groupIDs, fileID any) {
	occupied[key] = true
	groups, _ := groupIDs.([]any)
	for _, id := range groups {
		if group, ok := id.(string); ok {
			occupied[group] = true
		}
	}
	if id, ok := fileID.(string); ok {
		occupied[id] = true
	}
}

type sceneImportRemaps struct{ elements, groups, files map[string]string }

func importRemaps(elements []ycrdt.Object, occupied map[string]bool) sceneImportRemaps {
	fresh := func() string {
		for {
			id := uuid.NewString()
			if !occupied[id] {
				occupied[id] = true
				return id
			}
		}
	}
	out := sceneImportRemaps{elements: map[string]string{}, groups: map[string]string{}, files: map[string]string{}}
	for _, e := range elements {
		if whiteboard.ElementDeleted(e) {
			continue
		}
		out.elements[whiteboard.ElementString(e, "id")] = fresh()
		for _, group := range e.GetOr("groupIds").([]any) {
			key := group.(string)
			if _, present := out.groups[key]; !present {
				out.groups[key] = fresh()
			}
		}
		if key := whiteboard.ElementString(e, "fileId"); key != "" && out.files[key] == "" {
			out.files[key] = fresh()
		}
	}
	return out
}

func (r sceneImportRemaps) element(source ycrdt.Object, index string, updated int64) (string, *ycrdt.YMap) {
	fields := source.ToMap()
	id := r.elements[whiteboard.ElementString(source, "id")]
	fields["id"], fields["index"], fields["updated"] = id, index, updated
	for _, key := range []string{"frameId", "containerId"} {
		if previous := whiteboard.ElementString(source, key); previous != "" {
			fields[key] = r.elements[previous]
		}
	}
	if previous := whiteboard.ElementString(source, "fileId"); previous != "" {
		fields["fileId"] = r.files[previous]
	}
	groups := source.GetOr("groupIds").([]any)
	remapped := make([]any, len(groups))
	for i, group := range groups {
		remapped[i] = r.groups[group.(string)]
	}
	fields["groupIds"] = remapped
	for _, key := range []string{"startBinding", "endBinding"} {
		if binding, ok := source.GetOr(key).(ycrdt.Object); ok {
			binding = binding.ShallowClone()
			binding.Set("elementId", r.elements[whiteboard.ElementString(binding, "elementId")])
			fields[key] = binding
		}
	}
	bindings := map[string]any{}
	for _, edge := range whiteboard.BoundElements(source) {
		bindings[r.elements[whiteboard.ElementString(edge, "id")]] = whiteboard.ElementString(edge, "type")
	}
	fields["boundElements"] = ycrdt.NewYMap(bindings)
	return id, ycrdt.NewYMap(fields)
}
