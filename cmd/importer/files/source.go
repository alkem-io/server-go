package files

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/domain/entity"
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

func prepareLegacyLocator(ctx context.Context, target pgx.Tx, settingsPath string) (string, error) {
	settings, err := readLegacySettings(settingsPath)
	if err != nil {
		return "", err
	}
	return prepareLocator(ctx, target, settings.LegacyOrigins)
}

func prepareLocator(ctx context.Context, target pgx.Tx, legacyOrigins []string) (string, error) {
	var origins []string
	for _, origin := range legacyOrigins {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || strings.ContainsRune(origin, '#') {
			return "", errors.New("legacy_origins requires exact HTTP(S) origins without paths, credentials, queries or fragments")
		}
		origins = append(origins, regexp.QuoteMeta(origin))
	}
	prefix := ""
	if len(origins) > 0 {
		prefix = "(?:" + strings.Join(origins, "|") + ")?"
	}
	locator := `(?<![^[:space:]"'<(\[{])((?:` + prefix + `/api/private/rest/storage/document/|/api/files/)` +
		`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}))(?=$|[[:space:]/?#"'>)\]}])`
	_, err := target.Exec(ctx, `CREATE TEMP TABLE import_legacy_locator ON COMMIT DROP AS SELECT $1::text pattern`, locator)
	return locator, err
}

func read(ctx context.Context, source, target pgx.Tx, locator string) (projection, error) {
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
	err := source.QueryRow(ctx, sourceSQL, string(owners), locator).Scan(&result)
	return result, err
}

func deriveCarrierUses(ctx context.Context, target pgx.Tx, rows projection) error {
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
	_, err = target.Exec(ctx, contentSourceSQL)
	return err
}

// Owning references and candidate Matrix media can name a file outside the legacy bucket census.
func readNamedFiles(ctx context.Context, source, target pgx.Tx, hasHistory bool) ([]file, error) {
	candidates := `SELECT source_id FROM import_file_uses WHERE owns_file`
	if hasHistory {
		candidates += ` UNION ALL SELECT file_id FROM import_history WHERE locator_id IS NOT NULL AND rejected IS NULL`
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
