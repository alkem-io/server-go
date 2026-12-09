package matrixclient

import (
	"errors"
	"strings"

	"github.com/google/uuid"
)

var ErrForeignID = errors.New("foreign or malformed matrix id")

// MatrixIDs is the one Matrix address codec: `@<actor UUID>:<server>`,
// `!<space/room UUID>:<server>`, `$<message UUID>` and `mxc://<server>/<locator UUID>`, in canonical lowercase
// dashed text. Formatting performs no lookup. Foreign servers and noncanonical UUIDs are rejected without repair.
// Addresses confer no permission.
type MatrixIDs struct {
	Server string
	// System is the core service actor, resolved once at startup by its declared handle (app.ServiceActors):
	// the sender of computed state, addressed through User like any actor.
	System uuid.UUID
}

var nativeMessageCopyNamespace = uuid.MustParse("ff0e71c4-654c-59ea-9a37-634c7ae0e833")

func (m MatrixIDs) MediaCopyIntent(locator uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(nativeMessageCopyNamespace, locator[:])
}

func (m MatrixIDs) User(actor uuid.UUID) string { return "@" + actor.String() + ":" + m.Server }
func (m MatrixIDs) Room(id uuid.UUID) string    { return "!" + id.String() + ":" + m.Server }
func Event(id uuid.UUID) string                 { return "$" + id.String() }

func (m MatrixIDs) Media(locator uuid.UUID) string {
	return mediaURI(m.Server, locator.String())
}

func mediaURI(server, locator string) string { return "mxc://" + server + "/" + locator }

func (m MatrixIDs) MediaFromPath(server, locator string) (string, error) {
	uri := mediaURI(server, locator)
	_, err := m.ParseMedia(uri)
	return uri, err
}

func (m MatrixIDs) ParseMedia(uri string) (uuid.UUID, error) {
	rest, ok := strings.CutPrefix(uri, "mxc://")
	if !ok {
		return uuid.Nil, ErrForeignID
	}
	server, locator, ok := strings.Cut(rest, "/")
	if !ok || server != m.Server {
		return uuid.Nil, ErrForeignID
	}
	return canonicalUUID(locator)
}

func (m MatrixIDs) ParseUser(s string) (uuid.UUID, error) { return m.parse(s, "@") }
func (m MatrixIDs) ParseRoom(s string) (uuid.UUID, error) { return m.parse(s, "!") }

func ParseEvent(s string) (uuid.UUID, error) {
	local, ok := strings.CutPrefix(s, "$")
	if !ok {
		return uuid.Nil, ErrForeignID
	}
	return canonicalUUID(local)
}

func (m MatrixIDs) parse(s, sigil string) (uuid.UUID, error) {
	rest, ok := strings.CutPrefix(s, sigil)
	if !ok {
		return uuid.Nil, ErrForeignID
	}
	local, server, ok := strings.Cut(rest, ":")
	if !ok || server != m.Server {
		return uuid.Nil, ErrForeignID
	}
	return canonicalUUID(local)
}

// canonicalUUID accepts only the canonical text form: uuid.Parse alone also takes uppercase, braced, URN and
// compact spellings, which would give one identity several addresses.
func canonicalUUID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id.String() != s {
		return uuid.Nil, ErrForeignID
	}
	return id, nil
}
