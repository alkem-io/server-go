package resolver

import (
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func bootSpaceLeads(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) []model.Actor {
	if !n.CanReadField("leads") {
		return nil
	}
	result := make([]model.Actor, 0, len(n.Details.LeadIDs))
	for _, id := range n.Details.LeadIDs {
		actor := app.BootDocument(headers).Actor(id)
		if actor != nil && actor.Details.IsActor && (actor.FaceVisible() || actor.OwnIdentity) {
			result = append(result, bootActor(actor, headers))
		}
	}
	return result
}
