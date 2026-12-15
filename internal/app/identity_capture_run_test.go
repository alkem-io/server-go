package app

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/domain"
)

type captureRunSource struct {
	installed time.Time
	refusal   error
	hints     []IdentityCaptureHint
	acked     []int64
	beforeAck func()
}

func (s *captureRunSource) Check(context.Context) (time.Time, error) {
	if len(s.hints) == 0 {
		return time.Time{}, s.refusal
	}
	return s.installed, nil
}

func (s *captureRunSource) Next(context.Context) (*IdentityCaptureHint, error) {
	return &s.hints[0], nil
}

func (s *captureRunSource) Ack(_ context.Context, subject uuid.UUID, ids []int64) (int64, error) {
	if first := s.hints[0]; subject != first.IdentityID || !slices.Equal(ids, first.BatchIDs) {
		return 0, errors.New("acknowledgement selected a different batch")
	}
	s.acked = append(s.acked, ids...)
	s.beforeAck()
	s.hints = s.hints[1:]
	return 1, nil
}

func (s *captureRunSource) Wait(context.Context) error {
	return errors.New("unexpected poll wait while work remains")
}

func TestIdentityCaptureRunAcknowledgesCommittedBatchAndStopsOnMissingSource(t *testing.T) {
	service, repository, _, bootstrap := newBootstrap(t)
	installed := bootstrap.generations[0]
	repository.completed = &installed
	unavailable := errors.New("capture trigger unavailable")
	bound := repository.tx.binding.IdentityID
	source := &captureRunSource{installed: installed, refusal: unavailable, hints: []IdentityCaptureHint{
		{ID: 11, IdentityID: bound, Source: "identities", Op: "UPDATE", BatchIDs: []int64{11, 13}, IdentityDeleted: true},
	}}
	service.Source = source
	source.beforeAck = func() {
		require.False(t, repository.bound, "the write transaction finished before acknowledgement")
		require.Equal(t, "deleted", repository.tx.binding.State)
	}
	require.ErrorIs(t, service.Run(t.Context(), time.Second), unavailable)
	require.Equal(t, []int64{11, 13}, source.acked)
}

func TestIdentityCaptureRunAcknowledgesUnavailableRestore(t *testing.T) {
	service, repository, provider, bootstrap := newBootstrap(t)
	installed := bootstrap.generations[0]
	repository.completed = &installed
	repository.tx.binding.ParkedMode, repository.tx.binding.EntityType = "kept", "parked_actor"
	repository.bindings[0] = repository.tx.binding
	provider.observed[0].State = "active"
	hint := IdentityCaptureHint{ID: 11, IdentityID: repository.tx.binding.IdentityID, Source: "identities", Op: "UPDATE", BatchIDs: []int64{11}}
	ended := errors.New("capture fixture complete")
	source := &captureRunSource{installed: installed, refusal: ended, hints: []IdentityCaptureHint{hint}}
	source.beforeAck = func() {
		require.False(t, repository.bound)
		require.Zero(t, repository.tx.projects)
		require.Equal(t, "kept", repository.tx.binding.ParkedMode)
	}
	service.Source = source
	require.ErrorIs(t, service.projectHint(t.Context(), hint, false), ErrActorRestoreUnavailable)
	require.ErrorIs(t, service.Run(t.Context(), time.Second), ended)
	require.Equal(t, []int64{11}, source.acked)
}

func TestIdentityCaptureRunRetainsFailedBatch(t *testing.T) {
	service, repository, _, bootstrap := newBootstrap(t)
	installed := bootstrap.generations[0]
	repository.completed = &installed
	source := &captureRunSource{installed: installed, hints: []IdentityCaptureHint{
		{ID: 11, IdentityID: uuid.New(), Source: "identities", Op: "UPDATE", BatchIDs: []int64{11}},
	}}
	logCore, logs := observer.New(zap.WarnLevel)
	service.Source = source
	service.Logger = zap.New(logCore)
	require.ErrorContains(t, service.Run(t.Context(), time.Second), "unexpected poll wait")
	require.Equal(t, 1, logs.FilterMessage("identity capture projection failed").Len())
	require.Empty(t, source.acked)
}

func TestIdentityCaptureChildDeletionWithoutAuthorityOnlyUnconfirms(t *testing.T) {
	service, repository, provider, _ := newBootstrap(t)
	provider.readErr = domain.ErrNotFound
	bound := repository.tx.binding.IdentityID
	hint := IdentityCaptureHint{IdentityID: bound, Source: "identity_credentials", Op: "DELETE"}
	require.NoError(t, service.projectHint(t.Context(), hint, false))
	require.NotNil(t, repository.tx.reconciled)
	require.False(t, *repository.tx.reconciled)
	require.NotEqual(t, "deleted", repository.tx.binding.State)
	require.Equal(t, 1, provider.boundReads)
}
