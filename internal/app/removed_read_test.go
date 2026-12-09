package app_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// A removed read path is recognisable as its site and still answers the site's designed refusal.
func TestRemovedReadPathIsItsSiteAndItsDesignedRefusal(t *testing.T) {
	var err error = &app.RemovedReadPathError{Site: "reader-9", Refusal: domain.ErrUnavailable}
	require.ErrorIs(t, err, domain.ErrUnavailable)
	var removed *app.RemovedReadPathError
	require.True(t, errors.As(err, &removed))
	require.Equal(t, "reader-9", removed.Site)
}
