package kind

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

func init() {
	RegisterNotification("template_defaults_cleared", NotificationHandler{Resolve: templateDefaultsClearedNotice})
}

func templateDefaultsClearedNotice(ctx context.Context, event OutboxEvent, _ string, reads NotificationReads) (NotificationAudience, NotificationRenderer, error) {
	var cleared struct {
		Slots  []string    `json:"cleared_slots"`
		Stages []uuid.UUID `json:"cleared_stage_ids"`
	}
	if err := json.Unmarshal(event.Payload, &cleared); err != nil {
		return NotificationAudience{}, nil, err
	}
	scope := event.AggregateID
	var refs map[string][]uuid.UUID
	var path string
	if scope != entity.PlatformID {
		refs = map[string][]uuid.UUID{"spaces": {scope}}
		faces, err := reads.Faces(ctx, scope)
		if err != nil {
			return NotificationAudience{}, nil, err
		}
		path = faces[scope].Path
	}
	render := func(context.Context, NotificationRenderInput) (json.RawMessage, error) {
		return json.Marshal(struct {
			Title  string                 `json:"title"`
			Body   string                 `json:"body"`
			URL    string                 `json:"url,omitempty"`
			Refs   map[string][]uuid.UUID `json:"refs,omitempty"`
			Slots  []string               `json:"cleared_slots"`
			Stages []uuid.UUID            `json:"cleared_stage_ids"`
		}{"Template defaults cleared", "A template was retired and its default bindings in this scope were cleared.", path, refs, cleared.Slots, cleared.Stages})
	}
	return retirementRecipients(scope), render, nil
}

func retirementRecipients(scope uuid.UUID) NotificationAudience {
	if scope == entity.PlatformID {
		return recipientsAt(scope, "content-full-access").users()
	}
	return recipientsAt(scope, "admin").users()
}
