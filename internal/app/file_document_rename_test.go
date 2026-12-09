package app

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type documentNames struct {
	renamed      bool
	err          error
	title, named string
}

func (d *documentNames) RenameContentDocument(_ context.Context, _ uuid.UUID, displayName, fileName string) (bool, error) {
	d.title, d.named = displayName, fileName
	return d.renamed, d.err
}

// TestAnEditorRenameKeepsTheTypesExtension: legacy's updateCollaboraDocument; the file takes the display name plus the
// extension of its type, a blank or unstorable name never renames, and a file that is not one document's content is absent.
func TestAnEditorRenameKeepsTheTypesExtension(t *testing.T) {
	names := &documentNames{renamed: true}
	service := &FileRenameService{Documents: names}
	require.NoError(t, service.RenameContentDocument(t.Context(), uuid.New(), "  Plan  ", "docx"))
	require.Equal(t, []string{"Plan", "Plan.docx"}, []string{names.title, names.named})
	require.NoError(t, service.RenameContentDocument(t.Context(), uuid.New(), "Plan", ""))
	require.Equal(t, "Plan", names.named, "a type with no known extension keeps the bare name")

	require.ErrorIs(t, service.RenameContentDocument(t.Context(), uuid.New(), " ", "docx"), domain.ErrInvalid)
	require.ErrorIs(t, service.RenameContentDocument(t.Context(), uuid.New(), "a\u0007b", "docx"), domain.ErrInvalid)
	names.renamed = false
	require.ErrorIs(t, service.RenameContentDocument(t.Context(), uuid.New(), "Plan", "docx"), domain.ErrNotFound)
	names.err = errors.New("down")
	require.ErrorContains(t, service.RenameContentDocument(t.Context(), uuid.New(), "Plan", "docx"), "down")
}
