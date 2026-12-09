package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
)

func TestFileDownloadRequiresACoreGrantBeforeAnyMetadataOrBytes(t *testing.T) {
	service := &app.FileDownloadService{}
	file, reader, err := service.Open(t.Context(), fileverdict.FileReadGrant{}, false, "")
	require.ErrorIs(t, err, fileverdict.ErrDenied)
	require.Nil(t, reader)
	require.Equal(t, app.FileDownload{}, file)
}
