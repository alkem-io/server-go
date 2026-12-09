package testkit

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// NativeSpaceAboutDocument is the image-facet version of the space About page query, shared by the synthetic and real-import witnesses.
const NativeSpaceAboutDocument = `query NativeSpaceAbout($id: UUID!) {
  node(id: $id) {
    id
    entityType
    ... on Space {
      url
      depth
      parent { id url about { displayName } }
      about {
        displayName
        tagline
        description
        facets { namespace name value }
      }
    }
  }
}
`

// SpaceAboutResponse is the part of the answer the client's About page reads (CrdSpaceAboutPage.tsx:35-44).
type SpaceAboutResponse struct {
	Data *struct {
		Node *struct {
			ID         uuid.UUID
			EntityType string
			URL        *string
			Depth      int
			Parent     *struct{ ID uuid.UUID }
			About      struct{ DisplayName, Tagline, Description *string }
		}
	}
	Errors []json.RawMessage
}

// RequireTopSpace asserts a top-level space's answer: no error, its id, type, url and depth 0, no parent, and the
// displayName, tagline and description shown.
func (r SpaceAboutResponse) RequireTopSpace(t testing.TB, id uuid.UUID, url string, about [3]*string) {
	t.Helper()
	require.Empty(t, r.Errors)
	require.NotNil(t, r.Data)
	node := r.Data.Node
	require.NotNil(t, node)
	require.Equal(t, id, node.ID)
	require.Equal(t, "space", node.EntityType)
	require.Equal(t, url, *node.URL)
	require.Zero(t, node.Depth)
	require.Nil(t, node.Parent)
	require.Equal(t, about, [3]*string{node.About.DisplayName, node.About.Tagline, node.About.Description})
}
