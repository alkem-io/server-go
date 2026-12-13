package files

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/fileref"
)

type file struct {
	ID, Bucket    uuid.UUID
	OwnerID       uuid.UUID
	BucketOwner   uuid.UUID
	Creator       *uuid.UUID
	SourceID      *uuid.UUID
	CreatorAbsent bool
	StagedMedia   bool
	Key, Name     string
	MIME          string
	CreatedAt     time.Time
	Metadata      json.RawMessage
	Hash          string
	Size          int64
	MediaKey      *string
	Refusal       string

	CorrectedSVGMIME bool
}

type reference struct {
	ID, Owner, Bucket uuid.UUID
	File, Creator     *uuid.UUID
	URI, Slot, Area   string
	CarrierKind       string
	Name              string // the source visual name, kept as a fetched file's name (004 source-columns.tsv:102)
	Alt               *string
	Order             *int
	Aspect            *float64
	CreatedAt         time.Time
	Missing           bool

	AdditionalGalleryUpload bool
}

type projection struct {
	Files               []file
	References          []reference
	Buckets             json.RawMessage
	NamelessRoomAvatars int64
}

//go:embed source.sql
var sourceSQL string

//go:embed owners.sql
var prepareOwnersSQL string

//go:embed owner_source.sql
var ownerSourceSQL string

//go:embed matrix_uses.sql
var matrixUsesSQL string

func validateLegacyOrigins(origins []string) error {
	for _, origin := range origins {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || strings.ContainsRune(origin, '#') {
			return errors.New("legacy_origins requires exact HTTP(S) origins without paths, credentials, queries or fragments")
		}
	}
	return nil
}

func read(ctx context.Context, source, target pgx.Tx, origins []string) (projection, error) {
	var result projection
	var platform uuid.UUID
	if err := source.QueryRow(ctx, "SELECT id FROM admitted.platform").Scan(&platform); err != nil {
		return result, err
	}
	if _, err := target.Exec(ctx, prepareOwnersSQL); err != nil {
		return result, err
	}
	var owners json.RawMessage
	if err := target.QueryRow(ctx, ownerSourceSQL, platform, entity.PlatformID).Scan(&owners); err != nil {
		return result, err
	}
	if err := source.QueryRow(ctx, sourceSQL, string(owners)).Scan(&result); err != nil {
		return result, err
	}
	gallery := make(map[[2]uuid.UUID]bool)
	for i := range result.References {
		ref := &result.References[i]
		if locator, ok := fileref.ParseLegacyAsset(ref.URI, origins); ok {
			ref.File = &locator.ID
			if ref.Slot == "gallery" {
				key := [2]uuid.UUID{ref.Owner, locator.ID}
				ref.AdditionalGalleryUpload = gallery[key]
				gallery[key] = true
			}
		}
	}
	return result, nil
}

func deriveCarrierUses(ctx context.Context, target pgx.Tx, rows projection, origins []string, hasHistory bool) error {
	_, err := target.Exec(ctx, `CREATE TEMP TABLE import_legacy_files(
 source_id uuid PRIMARY KEY, bucket_owner uuid) ON COMMIT DROP`)
	if err != nil {
		return err
	}
	_, err = target.CopyFrom(ctx, pgx.Identifier{"import_legacy_files"},
		[]string{"source_id", "bucket_owner"}, pgx.CopyFromSlice(len(rows.Files), func(i int) ([]any, error) {
			file := rows.Files[i]
			return []any{file.ID, file.BucketOwner}, nil
		}))
	if err != nil {
		return err
	}
	var typed []reference
	for _, ref := range rows.References {
		if ref.File != nil && ref.Bucket != uuid.Nil && !ref.Missing {
			typed = append(typed, ref)
		}
	}
	_, err = target.CopyFrom(ctx, pgx.Identifier{"import_file_uses"},
		[]string{"source_id", "owner_id", "bucket_id", "used_at", "carrier_kind"}, pgx.CopyFromSlice(len(typed), func(i int) ([]any, error) {
			ref := typed[i]
			kind := ref.CarrierKind
			if kind == "" {
				kind = "profile_visual"
				if ref.Slot == "gallery" {
					kind = "gallery"
				}
			}
			var usedAt any
			if !ref.CreatedAt.IsZero() {
				usedAt = ref.CreatedAt
			}
			return []any{*ref.File, ref.Owner, ref.Bucket, usedAt, kind}, nil
		}))
	if err != nil {
		return err
	}
	return readContentUses(ctx, target, origins, hasHistory)
}

// Owning references and candidate Matrix media can name a file outside the legacy bucket census.
func readNamedFiles(ctx context.Context, source, target pgx.Tx, hasHistory bool) ([]file, error) {
	candidates := `SELECT source_id FROM import_file_uses WHERE owns_file`
	if hasHistory {
		candidates += ` UNION ALL SELECT source_id FROM import_uri_carriers WHERE family IN ('matrix_body','matrix_html')
  UNION ALL SELECT file_id FROM import_history WHERE locator_id IS NOT NULL AND rejected IS NULL`
	}
	rows, err := target.Query(ctx, `SELECT DISTINCT u.source_id FROM (`+candidates+`) u
 WHERE NOT EXISTS (SELECT FROM import_legacy_files f WHERE f.source_id=u.source_id)`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	var files []file
	err = source.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(r)),'[]') FROM (
 SELECT f.id "ID",f."createdBy" "Creator",NOT EXISTS(SELECT FROM public.actor a WHERE a.id=f."createdBy") "CreatorAbsent",
  f."externalID" "Key",f."displayName" "Name",f."mimeType" "MIME",f."createdDate" "CreatedAt",f.content_metadata "Metadata",
  NULLIF(f."externalReference",'') "MediaKey",'unmapped_source_bucket' "Refusal"
 FROM public.file f WHERE f.id=ANY($1::uuid[]) AND NOT EXISTS(
  SELECT FROM admitted.storage_bucket b WHERE b.id=f."storageBucketId")) r`, ids).Scan(&files)
	return files, err
}
