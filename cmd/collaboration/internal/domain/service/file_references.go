package service

import (
	"fmt"
	"slices"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/internal/fileref"
)

func collaborationRefs(doc *ycrdt.Doc, kind, origin string) []uuid.UUID {
	return fileref.IDs(func(visit func(uuid.UUID) uuid.UUID) { fileref.Yjs(doc, kind, origin, visit) })
}

func referenceKind(kind model.ContentType) string {
	switch kind {
	case model.ContentTypeMemo:
		return "richtext"
	case model.ContentTypeWhiteboard:
		return "excalidraw"
	default:
		return string(kind)
	}
}

func (r *Room) placeCandidateFiles(origin updateOrigin) ([]byte, error) {
	if origin.peer || r.deps.PlaceFiles == nil {
		return nil, nil
	}
	kind, site := referenceKind(r.content), r.deps.FileOrigin
	before := collaborationRefs(r.doc, kind, site)
	prior := make(map[uuid.UUID]bool, len(before))
	for _, id := range before {
		prior[id] = true
	}
	after := collaborationRefs(r.shadow, kind, site)
	added := slices.DeleteFunc(after, func(id uuid.UUID) bool { return prior[id] })
	if len(added) == 0 {
		return nil, nil
	}
	actor := origin.actor
	if member := r.members[origin.src]; member.actorID != nil {
		actor = *member.actorID
	}
	document, err := uuid.Parse(string(r.id))
	if err != nil {
		return nil, err
	}
	ctx, cancel := r.opCtx(r.ctx, "file placement")
	defer cancel()
	copies, err := r.deps.PlaceFiles(ctx, document, actor, added)
	if err != nil {
		return nil, backendLimited(ctx, err)
	}
	var changed bool
	for _, id := range added {
		if copies[id] == uuid.Nil {
			return nil, fmt.Errorf("cannot attach file reference %s", id)
		}
		changed = changed || copies[id] != id
	}
	if !changed {
		return nil, nil
	}
	fileref.Yjs(r.shadow, kind, site, fileref.Mapped(copies))
	return ycrdt.EncodeStateAsUpdate(r.shadow, ycrdt.EncodeStateVector(r.doc))
}
