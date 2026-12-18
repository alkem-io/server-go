package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/whiteboard"
)

// WhiteboardElementID is an Excalidraw scene key. Stored scenes may use arbitrary strings.
type WhiteboardElementID string

// WhiteboardOperation is the semantic operation supplied to edit_whiteboard_elements.
type WhiteboardOperation struct {
	Op          string               `json:"op"`
	Shape       *string              `json:"shape,omitempty"`
	Label       *string              `json:"label,omitempty"`
	FillColor   *string              `json:"fillColor,omitempty"`
	StrokeColor *string              `json:"strokeColor,omitempty"`
	X           *float64             `json:"x,omitempty"`
	Y           *float64             `json:"y,omitempty"`
	Width       *float64             `json:"width,omitempty"`
	Height      *float64             `json:"height,omitempty"`
	FontSize    *float64             `json:"fontSize,omitempty"`
	Text        *string              `json:"text,omitempty"`
	FromID      *WhiteboardElementID `json:"fromId,omitempty"`
	ToID        *WhiteboardElementID `json:"toId,omitempty"`
	ArrowLabel  *string              `json:"arrowLabel,omitempty"`
	ElementID   *WhiteboardElementID `json:"elementId,omitempty"`
}

func (op *WhiteboardOperation) UnmarshalJSON(data []byte) error {
	var head struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	var fields []string
	switch head.Op {
	case "addShape":
		fields = []string{"op", "shape", "label", "fillColor", "strokeColor", "x", "y", "width", "height"}
	case "addText":
		fields = []string{"op", "text", "fontSize", "strokeColor", "x", "y", "width"}
	case "connect":
		fields = []string{"op", "fromId", "toId", "arrowLabel"}
	case "setText":
		fields = []string{"op", "elementId", "text"}
	case "remove":
		fields = []string{"op", "elementId"}
	default:
		return fmt.Errorf("%w: unknown whiteboard operation", domain.ErrInvalid)
	}
	type operation WhiteboardOperation
	keys, err := DecodeStrictJSON(data, (*operation)(op), fields...)
	if err != nil {
		return err
	}
	for name, value := range keys {
		if string(value) == "null" {
			return fmt.Errorf("%w: null whiteboard operation field %q", domain.ErrInvalid, name)
		}
	}
	return nil
}

type WhiteboardEdit struct {
	Actor      uuid.UUID               `json:"actor"`
	Operations []WhiteboardOperation   `json:"operations,omitempty"`
	Import     *whiteboard.SceneImport `json:"import,omitempty"`
}

type WhiteboardOperationResult struct {
	Op         string                `json:"op"`
	ElementIDs []WhiteboardElementID `json:"elementIds"`
}

type WhiteboardEditResult struct {
	Outcome         string                      `json:"outcome"`
	AddedElementIDs []WhiteboardElementID       `json:"addedElementIds,omitempty"`
	Summary         []WhiteboardOperationResult `json:"summary,omitempty"`
}

const (
	WhiteboardEditSuccess       = "durable-success"
	WhiteboardEditIndeterminate = "indeterminate-after-go"
)

type WhiteboardEditor interface {
	EditWhiteboard(context.Context, uuid.UUID, WhiteboardEdit) (WhiteboardEditResult, error)
}

type WhiteboardEditService struct {
	Delegation ActorDelegationRepository
	Guard      Guard
	Editor     WhiteboardEditor
	Documents  *DocumentService
}

func (s WhiteboardEditService) Edit(ctx context.Context, board uuid.UUID, ops []WhiteboardOperation) (WhiteboardEditResult, error) {
	if len(ops) == 0 {
		return WhiteboardEditResult{}, domain.ErrInvalid
	}
	if err := s.admit(ctx, board); err != nil {
		return WhiteboardEditResult{}, err
	}
	return s.Editor.EditWhiteboard(ctx, board, WhiteboardEdit{Actor: AttributedActor(ctx), Operations: ops})
}

func (s WhiteboardEditService) admit(ctx context.Context, board uuid.UUID) error {
	if board == uuid.Nil {
		return domain.ErrInvalid
	}
	allowed, err := s.Guard.CheckPrivilege(ctx, VerdictActor(ctx), board, credential.PrivilegeUpdateContent())
	if err != nil {
		return err
	}
	if !allowed {
		return domain.ErrForbidden
	}
	return nil
}
