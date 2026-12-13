package files

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/fileref"
)

// PrepareDocuments runs the offline whiteboard and memo preparer (cmd/importer/offline/wb-rehome) with node when the
// source holds no import_preparation.document_rewrite yet: without it no embedded document image keeps a file.
func PrepareDocuments(ctx context.Context, source *pgxpool.Pool, sourceFile, legacyFile, preparedFile string, prepared *PreparedStorage, preparer string, out io.Writer) error {
	var exists bool
	if err := source.QueryRow(ctx, "SELECT to_regclass('import_preparation.document_rewrite') IS NOT NULL").Scan(&exists); err != nil || exists {
		return err
	}
	temporary, err := os.MkdirTemp("", "document-preparation-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temporary) }()
	// The preparer reads each snapshot body under its legacy key (the legacy volume, or the bodies staged from prepared
	// storage) and removes every reference to a file whose object the complete inventories prove absent: absent lists
	// those keys. An incomplete inventory fails here or in the import, as before.
	tree, config, absent := filepath.Join(temporary, "bodies"), preparedFile, map[string]bool{}
	if prepared == nil {
		settings, err := readLegacySettings(legacyFile)
		if err != nil {
			return err
		}
		sources, cids, err := openLegacySources(ctx, settings, receipt.Report{})
		if err != nil {
			return err
		}
		rows, err := source.Query(ctx, `SELECT DISTINCT "externalID" FROM file WHERE "externalID"<>''`)
		if err != nil {
			return err
		}
		keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, key := range keys {
			if !slices.Contains(cids, key) && !slices.ContainsFunc(sources, func(s legacySource) bool { return s.listed[key] }) {
				absent[key] = true
			}
		}
		tree, config = settings.Volume, legacyFile
	} else if _, _, absent, err = prepared.stageSnapshots(ctx, sourceFile, tree); err != nil {
		return err
	}
	keys := filepath.Join(temporary, "absent-keys")
	if err := os.WriteFile(keys, []byte(strings.Join(slices.Sorted(maps.Keys(absent)), "\n")), 0o600); err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "node", preparer, sourceFile, sourceFile, tree, config, keys) // #nosec G204 -- operator flags and the image's preparer
	command.Stdout, command.Stderr = out, os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("whiteboard and memo preparation (node %s): %w", preparer, err)
	}
	return nil
}

func readDocumentAssets(ctx context.Context, source, target pgx.Tx) error {
	if _, err := target.Exec(ctx, `
 CREATE TEMP TABLE import_document_rewrites(source_table text,source_id uuid,document_id uuid UNIQUE,snapshot bytea,
  assets jsonb NOT NULL,counts jsonb NOT NULL,refusal text,applied boolean NOT NULL DEFAULT false,owner_file_unavailable integer NOT NULL DEFAULT 0,unused_managed_locator integer NOT NULL DEFAULT 0,
  PRIMARY KEY(source_table,source_id)) ON COMMIT DROP`); err != nil {
		return err
	}
	staged, err := source.Query(ctx, `SELECT source_table,source_id,snapshot,assets,counts,refusal FROM import_preparation.document_rewrite`)
	if err != nil {
		return err
	}
	_, err = target.CopyFrom(ctx, pgx.Identifier{"import_document_rewrites"},
		[]string{"source_table", "source_id", "snapshot", "assets", "counts", "refusal"}, staged)
	staged.Close()
	if err != nil {
		return err
	}
	_, err = target.Exec(ctx, `
 INSERT INTO import_document_rewrites(source_table,source_id,document_id,assets,counts,refusal)
 SELECT m.source_table,m.source_id,d.id,'[]','{}',
  CASE WHEN m.source_table='whiteboard' THEN 'missing_whiteboard_preparation' ELSE 'missing_document_preparation' END
 FROM import_entity_ids m JOIN document d ON d.id=m.target_id
 WHERE m.source_table IN ('whiteboard','memo','callout_contribution_defaults')
 ON CONFLICT(source_table,source_id) DO UPDATE SET document_id=excluded.document_id;
 INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT a.source_id,w.document_id,entity_bucket(w.document_id),e.updated_at,
  CASE WHEN w.source_table='memo' THEN 'memo_image' ELSE 'whiteboard_image' END
 FROM import_document_rewrites w JOIN entity e ON e.id=w.document_id
 CROSS JOIN LATERAL jsonb_to_recordset(w.assets) a(source_id uuid)
 WHERE w.refusal IS NULL`)
	return err
}

func publishDocumentRewrites(ctx context.Context, target pgx.Tx, store *importStorage, rows []file, refs []reference, placed map[[2]uuid.UUID]int, origins []string) error {
	positions := make(map[uuid.UUID]int, len(rows))
	for i, f := range rows {
		positions[f.ID] = i
	}
	bodies := map[uuid.UUID]uuid.UUID{}
	for _, r := range refs {
		if r.Slot == "version" {
			bodies[r.Owner] = *r.File
		}
	}
	rewrites, err := target.Query(ctx, `
 SELECT w.document_id,w.source_table,w.snapshot,
  ARRAY(SELECT (a->>'source_id')::uuid FROM jsonb_array_elements(w.assets) a),
  ARRAY(SELECT COALESCE(a->>'staging_id',a->>'file_id')::uuid FROM jsonb_array_elements(w.assets) a)
 FROM import_document_rewrites w JOIN document d ON d.id=w.document_id
 WHERE w.refusal IS NULL`)
	if err != nil {
		return err
	}
	var applied, invalid []uuid.UUID
	// Keep native counts. The pgx int4 codec range-checks each integer[] operand.
	var unavailable, unused []int
	var ownerFiles, fileIDs []uuid.UUID
	var owner uuid.UUID
	var family string
	var snapshot []byte
	var sources, locators []uuid.UUID
	_, err = pgx.ForEachRow(rewrites, []any{&owner, &family, &snapshot, &sources, &locators}, func() error {
		body, ok := positions[bodies[owner]]
		if !ok {
			return nil
		}
		destinations := make(map[uuid.UUID]uuid.UUID, len(sources))
		for i, source := range sources {
			if index, present := placed[[2]uuid.UUID{source, owner}]; present {
				destinations[locators[i]] = rows[index].ID
			}
		}
		result, valid, err := applyDocumentRewrite(ctx, store, &rows[body], snapshot, family == "memo", destinations, origins)
		if err != nil {
			return err
		}
		if !valid {
			invalid = append(invalid, owner)
			return nil
		}
		applied = append(applied, owner)
		unavailable, unused = append(unavailable, result.unavailable), append(unused, result.unused)
		for _, id := range result.files {
			ownerFiles, fileIDs = append(ownerFiles, owner), append(fileIDs, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := target.Exec(ctx, `
 UPDATE import_document_rewrites w SET applied=true,owner_file_unavailable=r.unavailable,unused_managed_locator=r.unused
 FROM unnest($1::uuid[],$2::integer[],$3::integer[]) r(id,unavailable,unused) WHERE w.document_id=r.id`, applied, unavailable, unused); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, `
 INSERT INTO import_decoded_file_uses(owner_id,file_id)
 SELECT * FROM unnest($1::uuid[],$2::uuid[]) ON CONFLICT DO NOTHING`, ownerFiles, fileIDs); err != nil {
		return err
	}
	_, err = target.Exec(ctx, `
 UPDATE import_document_rewrites w SET refusal=CASE WHEN w.document_id=ANY(COALESCE($1::uuid[],'{}'))
  THEN 'invalid_snapshot' ELSE 'unavailable_rewritten_snapshot_operand' END
 WHERE w.refusal IS NULL AND NOT w.applied AND w.document_id IS NOT NULL`, invalid)
	return err
}

type documentRewrite struct {
	unavailable, unused int
	files               []uuid.UUID
}

// A successful preparation with a NULL snapshot is a no-op candidate. Check the actual backing body before marking
// it applied, including whiteboard map entries outside the set of live image elements inspected by older preparers.
func applyDocumentRewrite(
	ctx context.Context, store *importStorage, body *file, snapshot []byte, memo bool, destinations map[uuid.UUID]uuid.UUID, origins []string,
) (result documentRewrite, valid bool, err error) {
	prepared := snapshot != nil
	if !prepared {
		snapshot, err = store.readPublishedBytes(ctx, body.Hash)
		if err != nil {
			return result, false, err
		}
	}
	rewritten, result, err := remapDocumentImages(snapshot, memo, destinations, origins)
	if err != nil {
		return result, false, nil
	}
	if rewritten != nil {
		snapshot = rewritten
	}
	result.files, err = verifyDocumentImages(snapshot, memo, destinations, origins)
	if err != nil {
		return result, false, err
	}
	if prepared || rewritten != nil {
		body.Hash, err = store.publishBytes(ctx, snapshot)
		if err != nil {
			return result, false, err
		}
		body.Size = int64(len(snapshot))
	}
	return result, true, nil
}

func remapDocumentImages(snapshot []byte, memo bool, destinations map[uuid.UUID]uuid.UUID, origins []string) ([]byte, documentRewrite, error) {
	var result documentRewrite
	doc := yjs.NewDoc("import-checkpoint")
	defer doc.Destroy()
	if err := yjs.ApplyUpdateV2(doc, snapshot, nil); err != nil {
		return nil, result, err
	}
	locate := func(value any) (string, bool) {
		locator, _ := value.(string)
		ref, managed := fileref.ParseLegacyAsset(locator, origins)
		if !managed {
			return "", false
		}
		destination := destinations[ref.ID]
		if destination == uuid.Nil {
			return "", true
		}
		replacement := destination.String()
		if strings.HasPrefix(locator, fileref.Prefix) {
			replacement = ref.Canonical(destination)
		}
		return replacement, replacement != locator
	}
	changed := false
	doc.Transact(func(*yjs.Transaction) {
		if memo {
			changed, result.unavailable = remapMemoImages(doc.GetXMLFragment("default"), locate)
			return
		}
		live := liveBoardImageKeys(doc)
		files := doc.GetMap("files")
		for key, original := range files.Entries() {
			locator, _ := original.(string)
			if _, managed := fileref.ParseLegacyAsset(locator, origins); managed && !live[key] {
				files.Delete(key)
				changed = true
				result.unused++
				continue
			}
			if value, edit := locate(original); edit {
				changed = true
				if value == "" {
					files.Delete(key)
					result.unavailable++
				} else {
					files.Set(key, value)
				}
			}
		}
	}, nil)
	if !changed {
		return nil, result, nil
	}
	encoded, err := yjs.EncodeStateAsUpdateV2(doc, nil)
	return encoded, result, err
}

func liveBoardImageKeys(doc *yjs.Doc) map[string]bool {
	live := make(map[string]bool)
	for _, value := range doc.GetMap("elements").Entries() {
		if element, ok := value.(*yjs.YMap); ok && element.Get("type") == "image" {
			deleted, _ := element.Get("isDeleted").(bool)
			key, _ := element.Get("fileId").(string)
			if !deleted && key != "" {
				live[key] = true
			}
		}
	}
	return live
}

func verifyDocumentImages(snapshot []byte, memo bool, destinations map[uuid.UUID]uuid.UUID, origins []string) ([]uuid.UUID, error) {
	doc := yjs.NewDoc("verify-import-checkpoint")
	defer doc.Destroy()
	if err := yjs.ApplyUpdateV2(doc, snapshot, nil); err != nil {
		return nil, fmt.Errorf("decode remapped checkpoint: %w", err)
	}
	owned := make(map[uuid.UUID]bool, len(destinations))
	for _, id := range destinations {
		owned[id] = true
	}
	files := make(map[uuid.UUID]bool)
	bad := false
	check := func(value any) {
		locator, _ := value.(string)
		if ref, managed := fileref.ParseLegacyAsset(locator, origins); managed {
			bad = bad || !owned[ref.ID]
			files[ref.ID] = true
		}
	}
	if memo {
		for _, node := range doc.GetXMLFragment("default").QuerySelectorAll("image") {
			if image, ok := node.(*yjs.YXmlElement); ok {
				check(image.GetAttribute("src"))
			}
		}
	} else {
		for _, locator := range doc.GetMap("files").Entries() {
			check(locator)
		}
	}
	if bad {
		return nil, fmt.Errorf("a remapped checkpoint still names a file without an owner placement")
	}
	return slices.Collect(maps.Keys(files)), nil
}

func remapMemoImages(parent *yjs.YXmlFragment, locate func(any) (string, bool)) (changed bool, removed int) {
	children := parent.ToArray()
	for i := len(children) - 1; i >= 0; i-- {
		child, ok := children[i].(*yjs.YXmlElement)
		if !ok {
			continue
		}
		if child.NodeName != "image" {
			edited, count := remapMemoImages(&child.YXmlFragment, locate)
			changed, removed = changed || edited, removed+count
			continue
		}
		if value, managed := locate(child.GetAttribute("src")); managed {
			changed = true
			if value != "" {
				child.SetAttribute("src", value)
				continue
			}
			alt, _ := child.GetAttribute("alt").(string)
			parent.Delete(i, 1)
			if alt != "" {
				text := yjs.NewYXmlText()
				text.Insert(0, alt, yjs.Object{})
				parent.Insert(i, yjs.ArrayAny{text})
			}
			removed++
		}
	}
	return changed, removed
}
