package files

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/gabriel-vasile/mimetype"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/rooms"
	"github.com/alkem-io/server-go/internal/adapter/imaging"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

type Result struct {
	SourceFiles, SourceReferences   int
	FilesWritten, ReferencesWritten int
	PictureIDs, InlineIDs           []uuid.UUID
	copies                          []receipt.FileCopy
	Counts                          receipt.Report
	Losses                          map[string][]uuid.UUID
}

const svgMIME = "image/svg+xml"

//go:embed files_write.sql
var writeSQL string

//go:embed profile_slots.sql
var ProfileSlotsSQL string

//go:embed profile_avatar_locators.sql
var ProfileAvatarLocatorsSQL string

const fileUseInputSQL = `
 CREATE TEMP TABLE import_file_uses(
  source_id uuid NOT NULL,owner_id uuid NOT NULL,bucket_id uuid,used_at timestamptz,carrier_kind text NOT NULL,
  owns_file boolean NOT NULL DEFAULT true
 ) ON COMMIT DROP`

type fileUse struct{ Owner, Bucket, ID uuid.UUID }

func planFileUses(ctx context.Context, target pgx.Tx, originals []file, report receipt.Report) ([]file, error) {
	rows, err := target.Query(ctx, destinationUsesSQL)
	if err != nil {
		return nil, err
	}
	uses := make(map[uuid.UUID][]fileUse)
	var source uuid.UUID
	var use fileUse
	if _, err := pgx.ForEachRow(rows, []any{&source, &use.Owner, &use.Bucket, &use.ID}, func() error {
		uses[source] = append(uses[source], use)
		return nil
	}); err != nil {
		return nil, err
	}
	for i, original := range originals {
		for _, use := range uses[original.ID] {
			placed := original
			placed.ID, placed.OwnerID, placed.Bucket = use.ID, use.Owner, use.Bucket
			placed.Refusal, placed.StagedMedia = "", false
			if use.ID == original.ID {
				originals[i] = placed
			} else {
				placed.SourceID, placed.MediaKey = &original.ID, nil
				originals = append(originals, placed)
			}
		}
	}
	var unused []uuid.UUID
	originals = slices.DeleteFunc(originals, func(f file) bool {
		if f.OwnerID != uuid.Nil || f.Refusal != "" || f.StagedMedia {
			return false
		}
		unused = append(unused, f.ID)
		return true
	})
	report["FIL02/unused"] = receipt.Count{Read: int64(len(unused))}
	report.Refuse("FIL02/unused", "no_admitted_owning_use_or_pointer", unused...)
	return originals, nil
}

// CheckOneOwner refuses a file claimed by two owners, then records each file's one owner.
func CheckOneOwner(ctx context.Context, target pgx.Tx) error {
	var shared int
	if err := target.QueryRow(ctx, `SELECT count(*) FROM (
  SELECT file_id FROM import_file_owners GROUP BY file_id HAVING count(*)>1) files`).Scan(&shared); err != nil {
		return err
	}
	if shared != 0 {
		return fmt.Errorf("%d imported files have multiple owners", shared)
	}
	if _, err := target.Exec(ctx, `UPDATE file f SET owner_entity_id=o.owner_id FROM import_file_owners o WHERE f.id=o.file_id`); err != nil {
		return err
	}
	var invalid int
	if err := target.QueryRow(ctx, `SELECT count(*) FROM import_decoded_file_uses u
 LEFT JOIN file f ON f.id=u.file_id WHERE f.owner_entity_id IS DISTINCT FROM u.owner_id`).Scan(&invalid); err != nil {
		return err
	}
	if invalid != 0 {
		return fmt.Errorf("%d decoded file references do not have the owning entity as their file owner", invalid)
	}
	return nil
}

//nolint:gocyclo // one linear files pass: read, locate, copy, publish, write, count
func Import(ctx context.Context, source, target pgx.Tx, storagePath, legacyStoragePath string, prepared *PreparedStorage, hasHistory bool) (result Result, err error) {
	var origins []string
	if prepared == nil {
		settings, err := readLegacySettings(legacyStoragePath)
		if err != nil {
			return result, err
		}
		origins = settings.LegacyOrigins
	} else {
		origins = prepared.config.LegacyOrigins
	}
	if err := validateLegacyOrigins(origins); err != nil {
		return result, err
	}
	sourceRows, err := read(ctx, source, target, origins)
	if err != nil {
		return result, err
	}
	documentRefs, err := readDocumentRefs(ctx, source, target)
	if err != nil {
		return result, err
	}
	sourceRows.References = append(sourceRows.References, documentRefs...)
	if _, err := target.Exec(ctx, fileUseInputSQL); err != nil {
		return result, err
	}
	if err := deriveCarrierUses(ctx, target, sourceRows, origins, hasHistory); err != nil {
		return result, err
	}
	if err := readDocumentAssets(ctx, source, target); err != nil {
		return result, err
	}
	named, err := readNamedFiles(ctx, source, target, hasHistory)
	if err != nil {
		return result, err
	}
	sourceRows.Files = append(sourceRows.Files, named...)
	if err := markFileInventory(ctx, target, sourceRows, named); err != nil {
		return result, err
	}
	result.Counts = receipt.Report{}
	result.Counts["FIL04/nameless_room_avatar"] = receipt.Count{Read: sourceRows.NamelessRoomAvatars, Skipped: sourceRows.NamelessRoomAvatars}
	result.SourceFiles, result.SourceReferences, result.Losses = len(sourceRows.Files), len(sourceRows.References), map[string][]uuid.UUID{}
	var targets []app.FileStorageTarget
	if prepared == nil {
		targets, err = readStorageTargets(storagePath)
		if err != nil {
			return result, err
		}
	} else {
		targets = prepared.targets
	}
	store, err := openStorage(ctx, targets)
	if err != nil {
		return result, err
	}
	recordKeys := make(map[string]bool, len(sourceRows.Files))
	for _, original := range sourceRows.Files {
		recordKeys[original.Key] = true
	}
	if prepared == nil {
		err = store.migrateLegacy(ctx, legacyStoragePath, recordKeys, result.Counts)
	} else {
		err = store.adoptPrepared(ctx, prepared, recordKeys, result.Counts)
	}
	if err != nil {
		return result, err
	}
	if hasHistory {
		var available []uuid.UUID
		for _, f := range sourceRows.Files {
			if _, ok := store.blob(f.Key); f.MediaKey != nil && ok {
				available = append(available, f.ID)
			}
		}
		if err := rooms.AdmitHistory(ctx, target, available); err != nil {
			return result, err
		}
		if _, err := target.Exec(ctx, matrixUsesSQL); err != nil {
			return result, err
		}
	}
	originals, err := planFileUses(ctx, target, sourceRows.Files, result.Counts)
	if err != nil {
		return result, err
	}
	files, lost := readOriginals(store, originals, &result)
	var staged int
	placed := make(map[[2]uuid.UUID]int)
	for i, f := range files {
		if f.StagedMedia {
			staged++
		}
		if f.SourceID != nil {
			result.copies = append(result.copies, receipt.FileCopy{
				SourceID: *f.SourceID, TargetID: f.ID,
				OwnerID: f.OwnerID, Reason: "additional_owner",
			})
		}
		if f.OwnerID != uuid.Nil {
			source := f.ID
			if f.SourceID != nil {
				source = *f.SourceID
			}
			placed[[2]uuid.UUID{source, f.OwnerID}] = i
		}
	}
	files, refs, err := copyReferences(ctx, store, files, placed, sourceRows.References, lost, &result)
	if err != nil {
		return result, err
	}
	inlineFiles, inlineRefs, err := publishInlineBodies(ctx, target, store)
	if err != nil {
		return result, err
	}
	for _, f := range inlineFiles {
		result.InlineIDs = append(result.InlineIDs, f.ID)
	}
	files, refs = append(files, inlineFiles...), append(refs, inlineRefs...)
	if err := publishDocumentRewrites(ctx, target, store, files, refs, placed, origins); err != nil {
		return result, err
	}
	result.FilesWritten = len(files) - staged
	blobs := slices.AppendSeq(make([]storedBlob, 0, len(store.blobs)), maps.Values(store.blobs))
	slices.SortFunc(blobs, func(a, b storedBlob) int { return strings.Compare(a.Hash, b.Hash) })
	payload, err := json.Marshal(struct {
		Files      []file
		References []reference
		Targets    []app.FileStorageTarget
		Blobs      []storedBlob
		Buckets    json.RawMessage
	}{files, refs, targets, blobs, sourceRows.Buckets})
	if err != nil {
		return result, err
	}
	if _, err = target.Exec(ctx, writeSQL+documentsWriteSQL, pgx.QueryExecModeSimpleProtocol, string(payload)); err != nil {
		return result, err
	}
	if err = target.QueryRow(ctx, "SELECT count(*) FROM import_file_owners").Scan(&result.ReferencesWritten); err != nil {
		return result, err
	}
	if err := prepareContentRewrites(ctx, target, origins); err != nil {
		return result, err
	}
	var documentCounts receipt.Report
	if err = target.QueryRow(ctx, "FETCH ALL FROM import_documents_report").Scan(&documentCounts); err != nil {
		return result, err
	}
	maps.Copy(result.Counts, documentCounts)
	if _, err = target.Exec(ctx, "CLOSE import_documents_report"); err != nil {
		return result, err
	}
	copyIDs := make([]uuid.UUID, len(result.copies))
	for i, copy := range result.copies {
		copyIDs[i] = copy.TargetID
	}
	result.Counts["import_created_file/copy"] = receipt.Count{
		Written: int64(len(copyIDs)), AlteredIDs: copyIDs, FileCopies: result.copies,
	}
	originalsWritten := int64(result.FilesWritten - len(result.copies) - len(result.PictureIDs) - len(result.InlineIDs))
	for _, area := range []string{"EXT02", "FIL02"} {
		result.Counts[area] = receipt.Count{Read: int64(result.SourceFiles), Written: originalsWritten}
		for _, f := range sourceRows.Files {
			if reason := lost[f.ID]; reason != "" {
				result.Counts.Refuse(area, reason, f.ID)
			}
		}
	}
	for _, f := range sourceRows.Files {
		if !f.StagedMedia {
			continue
		}
		const area = "FIL04/staging"
		count := result.Counts[area]
		count.Read++
		result.Counts[area] = count
		reason := lost[f.ID]
		if reason == "" {
			reason = "missing_synapse_capture"
		}
		result.Counts.Refuse(area, reason, f.ID)
	}
	return result, nil
}

func markFileInventory(ctx context.Context, target pgx.Tx, input projection, named []file) error {
	known := make(map[uuid.UUID]bool, len(input.Files))
	for _, f := range input.Files {
		known[f.ID] = true
	}
	for i := range input.References {
		ref := &input.References[i]
		if ref.File != nil {
			ref.Missing = !known[*ref.File]
		}
	}
	_, err := target.CopyFrom(ctx, pgx.Identifier{"import_legacy_files"}, []string{"source_id"}, pgx.CopyFromSlice(len(named), func(i int) ([]any, error) {
		return []any{named[i].ID}, nil
	}))
	return err
}

func readOriginals(store *importStorage, originals []file, result *Result) ([]file, map[uuid.UUID]string) {
	lost := map[uuid.UUID]string{}
	files := []file{}
	for _, original := range originals {
		if original.Refusal != "" {
			lost[original.ID] = original.Refusal
			result.Losses[original.Refusal+"/files"] = append(result.Losses[original.Refusal+"/files"], original.ID)
			continue
		}
		object, found := store.blob(original.Key)
		if !found {
			lost[original.ID] = "source_bytes_unavailable"
			result.Losses["source_bytes_unavailable/files"] = append(result.Losses["source_bytes_unavailable/files"], original.ID)
			result.Losses["source_bytes_unavailable/owners"] = append(result.Losses["source_bytes_unavailable/owners"], original.Bucket)
			continue
		}
		original.Hash, original.Size = object.Hash, object.Size
		if object.svg && app.NormalizeMIME(original.MIME) != svgMIME {
			original.MIME, original.CorrectedSVGMIME = svgMIME, true
		}
		files = append(files, original)
	}
	return files, lost
}

//nolint:gocyclo // one pass over the references, one branch per counted outcome
func copyReferences(ctx context.Context, store *importStorage, files []file, placed map[[2]uuid.UUID]int, references []reference, lost map[uuid.UUID]string, result *Result) ([]file, []reference, error) {
	var err error
	refs := []reference{}
	var galleryCopies []uuid.UUID
	for _, ref := range references {
		count := result.Counts[ref.Area]
		count.Read++
		result.Counts[ref.Area] = count
		var original file
		if ref.File != nil {
			reason := lost[*ref.File]
			if ref.Missing {
				reason = "source_record_absent"
				result.Losses[reason+"/files"] = append(result.Losses[reason+"/files"], *ref.File)
			}
			if reason != "" {
				result.Counts.Refuse(ref.Area, reason, ref.ID)
				result.Losses[reason+"/visuals"] = append(result.Losses[reason+"/visuals"], ref.ID)
				result.Losses[reason+"/owners"] = append(result.Losses[reason+"/owners"], ref.Owner)
				continue
			}
			index, found := placed[[2]uuid.UUID{*ref.File, ref.Owner}]
			if !found {
				result.Counts.Refuse(ref.Area, "source_file_not_admitted", ref.ID)
				result.Losses["source_file_not_admitted/files"] = append(result.Losses["source_file_not_admitted/files"], *ref.File)
				result.Losses["source_file_not_admitted/owners"] = append(result.Losses["source_file_not_admitted/owners"], ref.Owner)
				continue
			}
			original = files[index]
			if ref.AdditionalGalleryUpload {
				// Independently uploaded gallery entries stay distinct.
				original.ID, err = uuid.NewV7()
				if err != nil {
					return nil, nil, err
				}
				original.OwnerID, original.SourceID, original.MediaKey = uuid.Nil, nil, nil
				files = append(files, original)
				result.copies = append(result.copies, receipt.FileCopy{
					SourceID: *ref.File, TargetID: original.ID,
					OwnerID: ref.Owner, CarrierID: &ref.ID, Reason: "distinct_gallery_entry",
				})
				galleryCopies = append(galleryCopies, original.ID)
			}
			ref.File = &original.ID
		} else {
			var reason string
			original, reason, err = importPicture(ctx, store, ref)
			if err != nil {
				return nil, nil, err
			}
			if reason != "" {
				result.Counts.Refuse(ref.Area, reason, ref.ID)
				result.Losses[reason+"/visuals"] = append(result.Losses[reason+"/visuals"], ref.ID)
				result.Losses[reason+"/owners"] = append(result.Losses[reason+"/owners"], ref.Owner)
				continue
			}
			files = append(files, original)
			result.PictureIDs = append(result.PictureIDs, original.ID)
			ref.File = &original.ID
		}
		count.Written++
		result.Counts[ref.Area] = count
		refs = append(refs, ref)
	}
	result.Counts["FIL04/gallery_copies"] = receipt.Count{Written: int64(len(galleryCopies)), AlteredIDs: galleryCopies}
	return files, refs, nil
}

func importPicture(ctx context.Context, store *importStorage, ref reference) (result file, reason string, err error) {
	stage, reason, err := fetchPicture(ctx, store.stager, ref.URI)
	if err != nil || reason != "" {
		return result, reason, err
	}
	defer func() { err = errors.Join(err, stage.Discard()) }()
	processor, err := imaging.New(ctx, zap.NewNop(), config.FileImaging{PixelBudget: 100000000})
	if err != nil {
		return result, "", err
	}
	result, reason, err = picture(ctx, processor, stage, ref)
	if err != nil || reason != "" {
		return result, reason, err
	}
	blob, err := store.store(ctx, stage)
	result.Hash = blob.Hash
	return result, "", err
}

func picture(ctx context.Context, processor app.ImageProcessor, stage app.StagedBlob, ref reference) (result file, reason string, err error) {
	reader, err := stage.Open(ctx)
	if err != nil {
		return result, "", err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	measured, err := mimetype.DetectReader(reader)
	if err != nil {
		return result, "", err
	}
	result.MIME = measured.String()
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return result, "", err
	}
	input := &fetchReader{Reader: reader}
	width, height, err := processor.MeasureDims(ctx, input, result.MIME)
	if ctx.Err() != nil {
		return result, "", ctx.Err()
	}
	if input.failure != nil {
		return result, "", input.failure
	}
	if err != nil {
		return result, "invalid_picture", nil
	}
	result.ID, err = uuid.NewV7()
	if err != nil {
		return result, "", err
	}
	// Keep the resolved owner bucket and source visual name.
	result.Bucket, result.Name, result.CreatedAt, result.Size = ref.Bucket, ref.Name, ref.CreatedAt, stage.Size()
	result.Metadata, err = json.Marshal(map[string]int{"imageWidth": width, "imageHeight": height})
	return result, "", err
}
