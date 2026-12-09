package reporting

import (
	"cmp"

	"github.com/google/uuid"
)

// legacyTypes is the legacy authorType vocabulary; every other actor, a missing one included, is "unknown".
var legacyTypes = map[string]string{"user": "user", "organization": "organization", "virtual_contributor": "virtual-contributor",
	"space": "space", "account": "account"}

func authorType(actor Actor) string {
	return cmp.Or(legacyTypes[actor.EntityType], "unknown")
}

// alkemioUser uses the affiliation frozen with the actor fact.
func alkemioUser(actor Actor) bool {
	return actor.EntityType == "user" && actor.Alkemio
}

// authorFields sets the single-author fields: guests and the anonymous or a vanished actor have no author.
func authorFields(body map[string]any, id uuid.UUID, actors map[uuid.UUID]Actor) {
	actor, found := actors[id]
	guest, anonymous := actor.EntityType == "guest", !found || actor.EntityType == "anonymous"
	body["authorType"], body["alkemio"], body["guest"], body["anonymous"] = authorType(actor), alkemioUser(actor), guest, anonymous
	if guest {
		body["guestName"] = actor.GuestName
	} else if !anonymous {
		body["author"] = id
	}
}

// officeFields groups an office window's actors by authorType; alkemio needs a user, no unknown actor, only alkem.io users.
func officeFields(body map[string]any, write, readonly []uuid.UUID, actors map[uuid.UUID]Actor) {
	users, alkemio := 0, true
	group := func(ids []uuid.UUID) map[string][]uuid.UUID {
		out := map[string][]uuid.UUID{}
		for _, id := range ids {
			actor := actors[id]
			kind := authorType(actor)
			out[kind] = append(out[kind], id)
			if actor.EntityType == "user" {
				users++
			}
			alkemio = alkemio && kind != "unknown" && (actor.EntityType != "user" || alkemioUser(actor))
		}
		return out
	}
	body["writeActors"], body["readonlyActors"] = group(write), group(readonly)
	body["alkemio"] = alkemio && users > 0
}
