package app

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/kind"
)

func PostSubjectFact(name string, actor, id, parent uuid.UUID, rootSpace *uuid.UUID, postKind, framingKind, responseVisibility string, occurredAt time.Time, notify bool) (kind.OutboxEvent, error) {
	subjects := []uuid.UUID{}
	for _, target := range []uuid.UUID{id, parent} {
		if !slices.Contains(subjects, target) {
			subjects = append(subjects, target)
		}
	}
	if rootSpace != nil && !slices.Contains(subjects, *rootSpace) {
		subjects = append(subjects, *rootSpace)
	}
	payload, err := json.Marshal(struct {
		PostID             uuid.UUID  `json:"post_id"`
		ParentID           uuid.UUID  `json:"parent_id"`
		RootSpaceID        *uuid.UUID `json:"root_space_id,omitempty"`
		Kind               string     `json:"kind"`
		FramingKind        string     `json:"framing_kind,omitempty"`
		OccurredAt         time.Time  `json:"occurred_at"`
		Notify             bool       `json:"notify"`
		ResponseVisibility string     `json:"response_visibility,omitempty"`
		Refs               struct {
			Actors   []uuid.UUID `json:"actors"`
			Subjects []uuid.UUID `json:"subjects"`
		} `json:"refs"`
	}{PostID: id, ParentID: parent, RootSpaceID: rootSpace, Kind: postKind, FramingKind: framingKind, OccurredAt: occurredAt, Notify: notify, ResponseVisibility: responseVisibility, Refs: struct {
		Actors   []uuid.UUID `json:"actors"`
		Subjects []uuid.UUID `json:"subjects"`
	}{Actors: []uuid.UUID{actor}, Subjects: subjects}})
	return kind.OutboxEvent{Kind: name, AggregateID: id, Payload: payload}, err
}
