package resolver

import (
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func bootParkedActor(n *app.NodeHeader, about *model.About) interface {
	model.Actor
	model.Node
} {
	can := bootActorCan(n)
	switch n.Details.ParkedFrom {
	case "user", "guest":
		return &model.User{ID: n.ID, EntityType: n.Type, ActorType: n.Type, About: about,
			Skills: []string{}, Keywords: []string{}, Links: []model.Link{}, Can: can}
	case "organization":
		return &model.Organization{ID: n.ID, EntityType: n.Type, ActorType: n.Type, About: about,
			Tags: []string{}, Capabilities: []string{}, Links: []model.Link{}, Can: can}
	default:
		return &model.GenericActor{ID: n.ID, EntityType: n.Type, ActorType: n.Type, About: about, Can: can}
	}
}
