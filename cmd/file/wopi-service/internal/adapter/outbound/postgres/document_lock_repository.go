package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/postgres/generated"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
)

// DocumentLockRepository keeps the WOPI lock on the document whose content file the WOPI file is (document.wopi_lock,
// wopi_lock_expires_at, wopi_lock_acquired_at) instead of the imported locks table; every change is one conditional
// UPDATE, the same compare-and-set the imported queries made, with no row lock.
type DocumentLockRepository struct {
	db generated.DBTX
}

func NewDocumentLockRepository(db generated.DBTX) *DocumentLockRepository {
	return &DocumentLockRepository{db: db}
}

// errNoDocument means no document carries the file as its content: there is nothing to lock.
var errNoDocument = errors.New("no document carries this file as its content")

func (r *DocumentLockRepository) exec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := r.db.Exec(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (r *DocumentLockRepository) Create(ctx context.Context, lock *model.Lock) error {
	if lock == nil {
		return fmt.Errorf("lock is nil")
	}
	rows, err := r.exec(ctx, `UPDATE document SET wopi_lock=$2,wopi_lock_expires_at=$3,wopi_lock_acquired_at=$4
 WHERE content_file_id=$1::uuid`, lock.FileID, lock.LockID, lock.ExpiresAt, lock.CreatedAt)
	if err != nil {
		return err
	}
	if rows == 0 {
		return errNoDocument
	}
	return nil
}

func (r *DocumentLockRepository) FindByFileID(ctx context.Context, fileID string) (*model.Lock, error) {
	lock := &model.Lock{FileID: fileID}
	var acquired *time.Time
	err := r.db.QueryRow(ctx, `SELECT wopi_lock,wopi_lock_expires_at,wopi_lock_acquired_at FROM document
 WHERE content_file_id=$1::uuid AND wopi_lock IS NOT NULL AND wopi_lock_expires_at>now()`, fileID).
		Scan(&lock.LockID, &lock.ExpiresAt, &acquired)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if acquired != nil {
		lock.CreatedAt = *acquired
	}
	return lock, nil
}

func (r *DocumentLockRepository) compareAndSet(ctx context.Context, sql string, args ...any) error {
	rows, err := r.exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if rows == 0 {
		return port.ErrStaleLock
	}
	return nil
}

func (r *DocumentLockRepository) UpdateLockID(ctx context.Context, fileID, currentLockID, newLockID string, newExpiry model.Lock) error {
	return r.compareAndSet(ctx, `UPDATE document SET wopi_lock=$3,wopi_lock_expires_at=$4
 WHERE content_file_id=$1::uuid AND wopi_lock=$2 AND wopi_lock_expires_at>now()`, fileID, currentLockID, newLockID, newExpiry.ExpiresAt)
}

func (r *DocumentLockRepository) RefreshExpiry(ctx context.Context, fileID, lockID string, lock *model.Lock) error {
	if lock == nil {
		return fmt.Errorf("lock is nil")
	}
	return r.compareAndSet(ctx, `UPDATE document SET wopi_lock_expires_at=$3
 WHERE content_file_id=$1::uuid AND wopi_lock=$2 AND wopi_lock_expires_at>now()`, fileID, lockID, lock.ExpiresAt)
}

func (r *DocumentLockRepository) DeleteByFileID(ctx context.Context, fileID, lockID string) error {
	return r.compareAndSet(ctx, `UPDATE document SET wopi_lock=NULL,wopi_lock_expires_at=NULL,wopi_lock_acquired_at=NULL
 WHERE content_file_id=$1::uuid AND wopi_lock=$2`, fileID, lockID)
}

func (r *DocumentLockRepository) DeleteExpired(ctx context.Context) (int64, error) {
	return r.exec(ctx, `UPDATE document SET wopi_lock=NULL,wopi_lock_expires_at=NULL,wopi_lock_acquired_at=NULL
 WHERE wopi_lock IS NOT NULL AND wopi_lock_expires_at<now()`)
}

func (r *DocumentLockRepository) Takeover(ctx context.Context, fileID, oldLockID, newLockID string, newCreatedAt, newExpiresAt time.Time) error {
	return r.compareAndSet(ctx, `UPDATE document SET wopi_lock=$3,wopi_lock_acquired_at=$4,wopi_lock_expires_at=$5
 WHERE content_file_id=$1::uuid AND wopi_lock=$2`, fileID, oldLockID, newLockID, newCreatedAt, newExpiresAt)
}
