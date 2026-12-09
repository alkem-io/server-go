package canonical

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/service"
	"github.com/alkem-io/server-go/internal/app"
)

// Publisher is the WOPI service's queue port after the move: the rename event legacy's server consumed
// (collaboration-integration officeDocumentRename) is applied in the same binary instead of crossing a broker, and the
// contribution and view windows go through the outbox to NATS, with no consumer.
type Publisher struct {
	files   *FileService
	renames *app.FileRenameService
	events  *app.DocumentEventService
}

func NewPublisher(files *FileService, renames *app.FileRenameService, events *app.DocumentEventService) *Publisher {
	return &Publisher{files: files, renames: renames, events: events}
}

func (p *Publisher) Publish(ctx context.Context, topic string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	switch topic {
	case service.RenameTopic:
		return p.rename(ctx, raw)
	case service.ContributionTopic, service.ViewTopic:
		return p.window(ctx, topic == service.ContributionTopic, raw)
	}
	return fmt.Errorf("unknown WOPI topic %q", topic)
}

// window is the imported contribution event: documentId (the content file), writeActors, readonlyActors.
func (p *Publisher) window(ctx context.Context, modified bool, raw []byte) error {
	var event struct {
		DocumentID     uuid.UUID   `json:"documentId"`
		WriteActors    []uuid.UUID `json:"writeActors"`
		ReadonlyActors []uuid.UUID `json:"readonlyActors"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return fmt.Errorf("window event: %w", err)
	}
	return p.events.Window(p.files.asSystem(ctx), app.DocumentWindow{File: event.DocumentID, Modified: modified,
		WriteActors: event.WriteActors, ReadonlyActors: event.ReadonlyActors})
}

func (p *Publisher) rename(ctx context.Context, raw []byte) error {
	var event struct {
		DocumentID  uuid.UUID `json:"documentId"`
		DisplayName string    `json:"displayName"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return fmt.Errorf("rename event: %w", err)
	}
	document, err := p.files.FindByID(ctx, event.DocumentID.String())
	if err != nil {
		return err
	}
	if document == nil {
		return fmt.Errorf("rename event for unknown file %s", event.DocumentID)
	}
	extension, _ := model.ExtensionForMIME(document.MimeType)
	return p.renames.RenameContentDocument(p.files.asSystem(ctx), event.DocumentID, event.DisplayName, extension)
}

func (*Publisher) Close() error { return nil }
