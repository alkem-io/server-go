package logging_test

import (
	"bytes"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/logging"
)

func TestLifecycleErrorKeepsAuthoredMessagesAndSafeCauses(t *testing.T) {
	var output bytes.Buffer
	logger := logging.New(&output, "core", logging.Settings{})
	const private = "private-person@example.test"
	db := &pgconn.PgError{Code: "28P01", Message: private, Detail: private}
	path := &os.PathError{Op: private, Path: private, Err: syscall.EADDRINUSE}
	wrapped := logging.Diagnostic("database runtime").Wrap(db)
	require.Same(t, db, errors.Unwrap(wrapped))
	require.Equal(t, "database runtime: "+db.Error(), wrapped.Error())
	annotated := logging.Diagnostic("database rejection").Annotate(db)
	require.Same(t, db, errors.Unwrap(annotated))
	require.Equal(t, db.Error(), annotated.Error())
	require.Nil(t, logging.Diagnostic("successful shutdown").Wrap(nil))
	err := errors.Join(wrapped,
		logging.Diagnostic("public listener").Wrap(&net.OpError{Op: private, Err: path}),
		logging.Diagnostic("application startup requirement"), errors.New(private))
	logger.Error("server exited with error", logging.ErrorDetails(err))
	require.Contains(t, output.String(), `"errorMessage":"database runtime: PostgreSQL SQLSTATE 28P01: public listener: address already in use: application startup requirement"`)
	require.NotContains(t, output.String(), private)
	require.ErrorIs(t, err, syscall.EADDRINUSE)
	require.ErrorIs(t, err, db)

	output.Reset()
	logger.Error("ordinary request failure", zap.Error(err), zap.String("errorMessage", private))
	require.NotContains(t, output.String(), "errorMessage")
	require.NotContains(t, output.String(), private)
}
