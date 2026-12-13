package service

import (
	"context"
	"slices"
	"strings"

	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
)

// NewWhiteboardTextReader projects the committed checkpoint, independent of the live room.
func NewWhiteboardTextReader(metadata port.MetadataStore, checkpoints persistence.CheckpointStore, maxBytes int) func(context.Context, model.DocumentID) (string, error) {
	source := savedProjection{metadata: metadata, checkpoints: checkpoints, maxBytes: maxBytes}
	return func(ctx context.Context, id model.DocumentID) (string, error) {
		doc, err := source.open(ctx, id, model.ContentTypeWhiteboard)
		if err != nil {
			return "", err
		}
		defer doc.Destroy()

		elements := doc.GetMap("elements")
		var text []string
		for _, id := range slices.Sorted(slices.Values(elements.Keys())) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			element, ok := elements.Get(id).(*ycrdt.YMap)
			if !ok {
				return "", ErrSavedContent
			}
			deleted, _ := element.Get("isDeleted").(bool)
			if deleted || element.Get("type") != "text" {
				continue
			}
			if value, ok := element.Get("originalText").(string); ok && strings.TrimSpace(value) != "" {
				text = append(text, value)
			}
		}
		return strings.Join(text, " "), nil
	}
}
