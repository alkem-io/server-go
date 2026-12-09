package app

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/whiteboard"
)

type WhiteboardImportAsset struct {
	Source uuid.UUID
	MIME   string
	Data   []byte
}

type WhiteboardImportDestination struct {
	Bucket  uuid.UUID
	Limits  FileBucketLimits
	Sources map[uuid.UUID]WhiteboardImportSource
}

type WhiteboardImportSource struct {
	MIME         string
	Size         int64
	AlreadyOwned bool
}

// WhiteboardImportImageMIMEs is the visual MIME vocabulary of legacy scene exports.
var WhiteboardImportImageMIMEs = strings.Fields("image/bmp image/jpg image/jpeg image/x-png image/png image/gif image/webp image/svg+xml image/avif image/heic image/heif")

func (s WhiteboardEditService) Import(ctx context.Context, board uuid.UUID, elements []json.RawMessage, assets map[string]WhiteboardImportAsset) (WhiteboardEditResult, error) {
	if err := s.admit(ctx, board); err != nil {
		return WhiteboardEditResult{}, err
	}
	input := whiteboard.SceneImport{Elements: elements, TargetFileIDs: make(map[string]uuid.UUID, len(assets))}
	if len(assets) != 0 {
		var err error
		input.TargetFileIDs, err = s.Documents.materializeWhiteboardAssets(ctx, board, assets)
		if err != nil {
			return WhiteboardEditResult{}, err
		}
	}
	return s.Editor.EditWhiteboard(ctx, board, WhiteboardEdit{Actor: AttributedActor(ctx), Import: &input})
}

func (s *DocumentService) materializeWhiteboardAssets(ctx context.Context, board uuid.UUID, assets map[string]WhiteboardImportAsset) (map[string]uuid.UUID, error) {
	keys := slices.Sorted(maps.Keys(assets))
	var sources, staged []uuid.UUID
	refs := make(map[string]uuid.UUID, len(assets))
	for _, key := range keys {
		if source := assets[key].Source; source != uuid.Nil {
			sources = append(sources, source)
			refs[key] = source
		}
	}
	if len(sources) < len(assets) {
		var bucket uuid.UUID
		if err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
			var err error
			bucket, err = admitWhiteboardAssets(ctx, tx.Documents(), board, sources)
			return err
		}); err != nil {
			return nil, err
		}
		for _, key := range keys {
			asset := assets[key]
			if asset.Source != uuid.Nil {
				continue
			}
			file, err := s.Files.Ingest(ctx, InternalFileCreate{Bucket: bucket, Creator: AttributedActor(ctx), Name: "whiteboard-image", MIME: asset.MIME, Temporary: true}, asset.Data)
			if err != nil {
				return nil, err
			}
			staged = append(staged, file)
			refs[key] = file
		}
	}
	var copies map[uuid.UUID]uuid.UUID
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		documents := tx.Documents()
		if _, err := admitWhiteboardAssets(ctx, documents, board, sources); err != nil {
			return err
		}
		var err error
		copies, err = documents.AttachWhiteboardImportAssets(ctx, board, sources, staged)
		return err
	})
	if err != nil {
		return nil, err
	}
	for key, asset := range assets {
		if asset.Source != uuid.Nil {
			refs[key] = copies[asset.Source]
		}
	}
	return refs, nil
}

func admitWhiteboardAssets(ctx context.Context, documents DocumentWriteRepository, board uuid.UUID, sources []uuid.UUID) (uuid.UUID, error) {
	destination, err := documents.WhiteboardImportAssets(ctx, board, sources)
	if err != nil {
		return uuid.Nil, err
	}
	if destination.Bucket == uuid.Nil {
		return uuid.Nil, domain.ErrNotFound
	}
	policy := FileBucketPolicy{Allowed: true, OwnerBucket: true, MaxSize: destination.Limits.MaxSize, AllowedMIME: destination.Limits.AllowedMIME}
	for _, id := range sources {
		source, readable := destination.Sources[id]
		if !readable {
			return uuid.Nil, domain.ErrForbidden
		}
		if !slices.Contains(WhiteboardImportImageMIMEs, source.MIME) {
			return uuid.Nil, domain.ErrInvalid
		}
		if !source.AlreadyOwned {
			if err := policy.Admit(source.Size, source.MIME); err != nil {
				return uuid.Nil, err
			}
		}
	}
	return destination.Bucket, nil
}
