package app

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

// A task board admits one content document as its framing, through the same admit every creation path calls.
func TestPostDocumentPolicyAdmitsTaskBoardFraming(t *testing.T) {
	board := PostDocumentPolicy{ContentKind: "task_board"}
	for _, docType := range []string{"excalidraw", "richtext", "office_text"} {
		for _, requireVacancy := range []bool{false, true} {
			require.NoError(t, board.admit(PostDocumentContent, docType, requireVacancy), docType)
		}
	}
	occupied := PostDocumentPolicy{ContentKind: "task_board", SlotOccupied: true}
	require.ErrorIs(t, occupied.admit(PostDocumentContent, "excalidraw", true), domain.ErrConflict, "adoption and template copy need a vacant slot")
	require.NoError(t, occupied.admit(PostDocumentContent, "excalidraw", false))
	require.ErrorIs(t, board.admit(PostDocumentResponseDefault, "excalidraw", false), domain.ErrInvalid)
	for _, contentKind := range []string{"text", "cta", "poll"} {
		policy := PostDocumentPolicy{ContentKind: contentKind}
		require.ErrorIs(t, policy.admit(PostDocumentContent, "excalidraw", false), domain.ErrInvalid, contentKind)
	}
	require.NoError(t, PostDocumentPolicy{ContentKind: "document"}.admit(PostDocumentContent, "excalidraw", true))
}
