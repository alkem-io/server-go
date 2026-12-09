package main

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

func startMatrixDeliverySweeper(ctx context.Context, store *postgres.Store, coreActor uuid.UUID, calls bool, logger *zap.Logger) error {
	ctx = app.WithActor(ctx, app.ActorContext{Requester: coreActor, Effective: coreActor})
	if _, err := store.MatrixSyncIdle(ctx); err != nil {
		return logging.Diagnostic("load Matrix sync policy").Wrap(err)
	}
	interval := app.MatrixDeliveryRefreshInterval
	if calls {
		interval = time.Second
	}
	nextDelivery := time.Now()
	go app.TickLoop(ctx, interval, 0, func(ctx context.Context) error {
		var err error
		if !time.Now().Before(nextDelivery) {
			nextDelivery = time.Now().Add(app.MatrixDeliveryRefreshInterval)
			_, err = store.SweepMatrixDelivery(ctx)
		}
		if calls {
			err = errors.Join(err, store.SweepCallLeaves(ctx))
		}
		return err
	}, func(cause any, panicked bool) {
		logger.Error("Matrix delivery sweep failed", zap.Any("cause", cause), zap.Bool("panic", panicked))
	})
	return nil
}

func matrixRoomState(store *postgres.Store, ids matrixclient.MatrixIDs, calls bool) *app.NativeSyncService {
	return &app.NativeSyncService{Snapshots: postgres.NativeSyncSnapshots{
		Store: store,
		Readers: func(bound *postgres.Store) app.SyncReaders {
			projection := &app.NativeProjectionService{Repository: bound}
			renderer := matrixclient.SyncStates{IDs: ids, Computed: matrixclient.ComputedStateEvents{
				IDs: ids, Source: &app.NativeComputedStateService{Projection: projection, Descendants: bound.NativeHierarchy()},
			}}
			if calls {
				renderer.Calls = bound.CallRoomStates
			}
			return app.SyncReaders{
				Projection: projection,
				Membership: &app.NativeMembershipService{Repository: bound},
				Profiles:   bound.NativeSyncProfiles(),
				Renderer:   renderer,
			}
		},
	}}
}
