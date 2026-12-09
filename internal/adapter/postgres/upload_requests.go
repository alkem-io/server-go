package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) UploadAuthorization(ctx context.Context, owner uuid.UUID, privilege string, visual bool) (app.UploadAuthorization, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.UploadAuthorization, error) {
		rows, err := bound.q.ReadUploadAuthorization(ctx, sqlc.ReadUploadAuthorizationParams{
			Owners: []uuid.UUID{owner}, WritePrivilege: sqlc.AuthzPrivilege(privilege), Visual: visual,
		})
		if err != nil {
			return app.UploadAuthorization{}, mapErr(err)
		}
		if len(rows) == 0 {
			return app.UploadAuthorization{}, domain.ErrNotFound
		}
		policy := uploadAuthorization(rows[0])
		if visual {
			if err := json.Unmarshal(rows[0].Constraints, &policy.Constraints); err != nil {
				return app.UploadAuthorization{}, err
			}
			policy.HasProfile = rows[0].HasProfile
		}
		return policy, nil
	})
}

func uploadAuthorization(row sqlc.ReadUploadAuthorizationRow) app.UploadAuthorization {
	return app.UploadAuthorization{Bucket: row.BucketID, BucketMax: row.MaxFileSize, Used: row.UsedBytes,
		Quota: row.QuotaBytes, BucketMIME: row.AllowedMime, FlowMIME: row.FlowMime, Readable: row.Readable, Writable: row.Writable}
}
