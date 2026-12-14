package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
)

// prepareTemplateDocumentCopy admits the destination and source before staging a checkpoint in File.
// The final document write rechecks the source and attaches the checkpoint and its images.
func (s *TemplateWriteService) prepareTemplateDocumentCopy(ctx context.Context, scope uuid.UUID, kind AuthorizationEntityKind, in TemplateMetadataUpdate) (*preparedPostDocumentCopy, error) {
	if in.Init == nil || in.Init.Document == nil || in.Init.Document.Source == nil {
		return nil, nil
	}
	doc := in.Init.Document
	if doc.File != nil || doc.Blueprint != nil {
		return nil, nil // the document writer validates mutually exclusive inputs
	}
	var pending PostCopySnapshot
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if _, err := admitTemplateCreation(ctx, tx, scope, kind, in); err != nil {
			return err
		}
		source, err := readableDocumentSource(ctx, tx.DocumentCreation(), *doc.Source)
		if err != nil || source.Engine != engineYjs || source.Content == nil {
			return err
		}
		files, bucket, err := tx.TemplateWrites().WireArtifactSources(ctx, scope, []uuid.UUID{*source.Content})
		if err != nil {
			return err
		}
		file, ok := files[*source.Content]
		if !ok {
			return domain.ErrNotFound
		}
		pending = PostCopySnapshot{Document: *doc.Source, Bucket: bucket, File: file, DocType: source.DocType}
		return nil
	})
	if err != nil || pending.Document == uuid.Nil {
		return nil, err
	}
	if s.Documents == nil {
		return nil, ErrYjsCopyUnavailable
	}
	return s.Documents.preparePostSnapshot(ctx, pending)
}

// prepareWireArtifacts observes the bound sources before File stages immutable collaborative copies.
// The planner and file READ set check the original bindings again in the final transaction.
func (s *TemplateWriteService) prepareWireArtifacts(ctx context.Context, gate VerifiedOperation, kind AuthorizationEntityKind, in TemplateMetadataUpdate) (map[string]*preparedPostDocumentCopy, error) {
	var body documentBlueprint
	if json.Unmarshal(in.Blueprint, &body) != nil {
		return nil, nil
	}
	keys := map[string]bool{}
	for _, artifact := range body.Artifacts {
		if artifact.Engine == engineYjs {
			for _, key := range append(slices.Clone(artifact.Assets), artifact.Asset) {
				keys[key] = true
			}
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	if s.Documents == nil {
		return nil, ErrYjsCopyUnavailable
	}
	var bound postBlueprint
	if err := json.Unmarshal(body.Bindings, &bound.Bindings); err != nil {
		return nil, domain.ErrInvalid
	}
	all, _, err := postFileSources(bound, s.Documents.FileOrigin)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]uuid.UUID, len(keys))
	for key := range keys {
		ids[key] = all[key]
	}
	sources := slices.Collect(maps.Values(ids))
	files, bucket, err := s.readWireArtifactSources(ctx, gate, kind, in, sources)
	if err != nil {
		return nil, err
	}
	slots, err := wireArtifactSlots(body, ids, files)
	if err != nil {
		return nil, err
	}
	prepared := make(map[string]*preparedPostDocumentCopy, len(slots))
	for key, slot := range slots {
		prepared[key], err = s.Documents.stageCaptured(ctx, slot, bucket, false)
		if err != nil {
			return nil, err
		}
	}
	return prepared, nil
}

func (s *TemplateWriteService) readWireArtifactSources(ctx context.Context, gate VerifiedOperation, kind AuthorizationEntityKind,
	in TemplateMetadataUpdate, sources []uuid.UUID,
) (map[uuid.UUID]DocumentContentFile, uuid.UUID, error) {
	var files map[uuid.UUID]DocumentContentFile
	var bucket uuid.UUID
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		var err error
		if gate.Operation == "UPDATE" {
			err = requireDemands(ctx, tx.TemplateWrites(), gate.Resource, privilegeUpdate)
		} else {
			_, err = admitTemplateCreation(ctx, tx, gate.Resource, kind, in)
		}
		if err == nil {
			files, bucket, err = tx.TemplateWrites().WireArtifactSources(ctx, gate.Resource, sources)
		}
		return err
	})
	if err != nil {
		return nil, uuid.Nil, err
	}
	for _, id := range sources {
		if _, ok := files[id]; !ok {
			return nil, uuid.Nil, &fileref.UnavailableReference{ID: id}
		}
	}
	return files, bucket, nil
}

func wireArtifactSlots(body documentBlueprint, ids map[string]uuid.UUID, files map[uuid.UUID]DocumentContentFile) (map[string]CapturedSlot, error) {
	for key, id := range ids {
		file, manifest := files[id], body.Assets[key]
		if manifest.Digest != key || hex.EncodeToString(file.Hash) != key || float64(file.Size) != manifest.Size {
			return nil, invalidCarrier("wire artifact binding", domain.ErrInvalid)
		}
	}
	slots := map[string]CapturedSlot{}
	for key, artifact := range body.Artifacts {
		if artifact.Engine != engineYjs {
			continue
		}
		file := files[ids[artifact.Asset]]
		manifest := blueprintOfficeArtifact{Format: artifact.Format, Version: artifact.Version}
		if !manifest.matchesFormat(file) || artifact.Format != "application/octet-stream" || file.Size == 0 || slices.Contains(artifact.Assets, artifact.Asset) {
			return nil, invalidCarrier("wire collaborative artifact format", domain.ErrInvalid)
		}
		slot := CapturedSlot{File: &file.ID, Hash: file.Hash, Size: file.Size, MIME: file.MIME, Name: file.Name, Yjs: true}
		for _, key := range artifact.Assets {
			asset := files[ids[key]]
			slot.Assets = append(slot.Assets, CapturedAsset{ID: asset.ID, Hash: asset.Hash, Size: asset.Size})
		}
		slots[key] = slot
	}
	return slots, nil
}
