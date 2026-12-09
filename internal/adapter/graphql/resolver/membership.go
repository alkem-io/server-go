package resolver

import (
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func membershipVisibleActor(header *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) model.Actor {
	if header == nil || !header.OwnIdentity && !header.Has("READ_META") && !header.Has("READ") {
		return nil
	}
	return bootActor(header, headers)
}
