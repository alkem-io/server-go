package postgres

import (
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

func nativeRoomActivity(record app.MessageRecord, route kind.RoomActivitySource, path []sqlc.RecordNativeMessageTextWithActivityRow, actor app.ActorContext) kind.OutboxEvent {
	if len(path) < 2 {
		return kind.OutboxEvent{}
	}
	if !route.MatchesPost(path[0].PostKind, path[0].PostState) {
		return kind.OutboxEvent{}
	}
	subject := path[0].ID
	if route.RoomSubject {
		subject = record.ScopeID
	}
	space := 0
	for space < len(path) && path[space].EntityType == "post" {
		space++
	}
	if space == len(path) || path[space].EntityType != "space" {
		return kind.OutboxEvent{}
	}
	scope, root := path[space].ID, path[space].ID
	for i := space + 1; i < len(path) && path[i].EntityType == "space"; i++ {
		root = path[i].ID
	}
	actors := []uuid.UUID{actor.Effective}
	attribution := map[string]uuid.UUID{"effective": actor.Effective}
	if actor.Requester != actor.Effective {
		actors = append(actors, actor.Requester)
		attribution["initiator"] = actor.Requester
	}
	payload, _ := json.Marshal(map[string]any{
		"attribution": attribution, "occurred_at": record.OriginServerTS.UTC(),
		"subject_id": subject, "message_id": record.ID, "scope_id": scope, "root_space_id": root,
		"refs": map[string][]uuid.UUID{"actors": actors, "subjects": slices.Compact([]uuid.UUID{record.ScopeID, subject, record.ID, scope, root})},
	})
	return kind.OutboxEvent{Kind: route.Kind, AggregateID: record.ScopeID, Payload: payload}
}
