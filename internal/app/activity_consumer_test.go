package app_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
)

type activityReadError struct{ err error }

func (r activityReadError) MaterializeActivity(context.Context, app.OutboxMessage) (string, error) {
	return "dependency_retry", r.err
}

func TestActivityConsumerAcknowledgesOnlyMissingSources(t *testing.T) {
	writeFailure := errors.New("activity write failed")
	for _, tc := range []struct {
		name, warning string
		source, want  error
	}{
		{"missing", "activity delivery skipped", fmt.Errorf("transaction: %w", app.ErrOutboxSourceMissing), nil},
		{"read failure", "activity delivery failed", fmt.Errorf("transaction: %w", app.ErrOutboxSourceRead), app.ErrOutboxSourceRead},
		{"write failure", "activity delivery failed", writeFailure, writeFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			consumer := app.NewActivityConsumer(activityReadError{tc.source}, uuid.New(), zap.New(core))
			require.ErrorIs(t, consumer.Handle(t.Context(), app.OutboxMessage{ID: 1}), tc.want)
			require.Len(t, logs.FilterMessage(tc.warning).All(), 1)
		})
	}
}
