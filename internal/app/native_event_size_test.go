package app_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type sizedRenderer struct {
	bytes int
	err   error
}

func (r sizedRenderer) ClientEventBytes(app.MessageRecord) (int, error) { return r.bytes, r.err }

func TestNativeEventSizeAdmitsUpToTheBoundAndFailsClosed(t *testing.T) {
	rec := app.MessageRecord{ID: uuid.New(), ScopeID: uuid.New()}
	require.NoError(t, app.AdmitNativeEventSize(sizedRenderer{bytes: app.NativeEventMaxBytes}, rec), "exactly 65536 bytes is admitted")
	err := app.AdmitNativeEventSize(sizedRenderer{bytes: app.NativeEventMaxBytes + 1}, rec)
	require.ErrorIs(t, err, app.ErrNativeEventTooLarge, "one byte more is refused")
	require.ErrorIs(t, err, domain.ErrInvalid)
	err = app.AdmitNativeEventSize(sizedRenderer{err: errors.New("unrenderable")}, rec)
	require.Error(t, err)
	require.NotErrorIs(t, err, domain.ErrInvalid, "a render failure is not a client error")
	require.Error(t, app.AdmitNativeEventSize(nil, rec), "no renderer installed fails closed")
}
