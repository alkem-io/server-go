package postgres

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
)

const fileRepairPage = 100

type fileRepairCursor struct {
	id, secondary uuid.UUID
}

type fileRepairRow struct {
	fileRepairCursor
	owner   uuid.UUID
	values  map[string]*string
	channel string
}

type fileRepairPlan struct {
	carrier                                 fileref.Carrier
	keyColumn, secondaryColumn, ownerColumn string
	joinSQL, channelSQL                     string
}

func repairPlan(carrier fileref.Carrier) fileRepairPlan {
	plan := fileRepairPlan{carrier: carrier, keyColumn: "c.id", secondaryColumn: "'00000000-0000-0000-0000-000000000000'::uuid", ownerColumn: "c.id", channelSQL: "''"}
	switch carrier.Table {
	case "entity_attribute":
		plan.keyColumn, plan.ownerColumn, plan.secondaryColumn = "c.entity_id", "c.entity_id", "c.attribute_type_id"
	case "profile":
		plan.keyColumn, plan.ownerColumn = "c.entity_id", "c.entity_id"
	case "choice":
		plan.ownerColumn, plan.joinSQL = "s.owner_entity_id", " JOIN choice_set s ON s.id=c.choice_set_id"
	case "choice_set", "link":
		plan.ownerColumn = "c.owner_entity_id"
	case "message":
		plan.ownerColumn, plan.channelSQL = "c.scope_id", "COALESCE(t.options->>'channel',t.name)"
		plan.joinSQL = " JOIN attribute_type t ON t.id=c.kind_id"
	}
	return plan
}

func (p fileRepairPlan) page(ctx context.Context, b *BoundStore, after fileRepairCursor) ([]fileRepairRow, error) {
	values := make([]string, 0, len(p.carrier.Columns))
	for _, name := range p.carrier.Columns {
		values = append(values, "c."+pgx.Identifier{name}.Sanitize()+"::text")
	}
	rangeKey := p.keyColumn
	afterKey := "$1::uuid"
	order := p.keyColumn
	args := []any{after.id}
	if p.carrier.Table == "entity_attribute" {
		rangeKey, afterKey, order = "("+p.keyColumn+","+p.secondaryColumn+")", "($1::uuid,$2::uuid)", p.keyColumn+","+p.secondaryColumn
		args = append(args, after.secondary)
	}
	query := "SELECT " + p.keyColumn + "," + p.secondaryColumn + ",COALESCE(" + p.ownerColumn + ",platform_id())," + p.channelSQL + "," +
		strings.Join(values, ",") + " FROM " + pgx.Identifier{p.carrier.Table}.Sanitize() + " c" +
		p.joinSQL + " WHERE " + rangeKey + ">" + afterKey + " ORDER BY " + order + " LIMIT 100"
	rows, err := b.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (fileRepairRow, error) {
		result := fileRepairRow{values: make(map[string]*string, len(p.carrier.Columns))}
		columns := make([]*string, len(p.carrier.Columns))
		targets := append(make([]any, 0, 4+len(columns)), &result.id, &result.secondary, &result.owner, &result.channel)
		for i := range columns {
			targets = append(targets, &columns[i])
		}
		err := row.Scan(targets...)
		for i, name := range p.carrier.Columns {
			result.values[name] = columns[i]
		}
		return result, err
	})
}

func (p fileRepairPlan) rewrite(ctx context.Context, b *BoundStore, row fileRepairRow, totals *app.FileReferenceRepairCount) error {
	if p.carrier.Table == "message" {
		return countMessageFileReferences(ctx, b, row, totals)
	}
	ids := p.sourceFiles(b, row)
	if len(ids) == 0 {
		return nil
	}
	var removed int
	ctx = fileref.Automated(ctx, &removed)
	copies, err := b.copyTextFiles(ctx, row.owner, ids)
	if err != nil {
		return err
	}
	updated := make(map[string]*string)
	for _, name := range p.carrier.Columns {
		updated[name] = b.rewriteTextPointer(row.owner, row.values[name])
	}
	if p.carrier.Table == "link" {
		if err := repairLinkFiles(ctx, b, row, updated); err != nil {
			return err
		}
	}
	changed, err := p.save(ctx, b, row, updated)
	if err == nil && changed {
		totals.CarriersChanged++
		totals.ReferencesRemoved += removed
		for source, dest := range copies {
			if dest != uuid.Nil && dest != source {
				totals.FilesPlaced++
			}
		}
	}
	return err
}

func (p fileRepairPlan) sourceFiles(b *BoundStore, row fileRepairRow) []uuid.UUID {
	input := make([]string, 0, len(p.carrier.Columns))
	for _, name := range p.carrier.Columns {
		input = append(input, texts(row.values[name])...)
	}
	ids := b.mentionedFiles(input...)
	if p.carrier.Table == "link" && row.values["file_id"] != nil {
		uri := *row.values["uri"]
		if _, managed := fileref.Parse(uri, b.fileOrigin); !managed && !strings.HasPrefix(uri, "mxc://") {
			ids = append(ids, uuid.MustParse(*row.values["file_id"]))
		}
	}
	return ids
}

func countMessageFileReferences(ctx context.Context, b *BoundStore, row fileRepairRow, totals *app.FileReferenceRepairCount) error {
	ids := fileref.IDs(func(visit func(uuid.UUID) uuid.UUID) {
		fileref.Message([]byte(*row.values["payload"]), b.fileOrigin, visit)
	})
	if len(ids) == 0 {
		return nil
	}
	owned, err := b.q.OwnerFileSources(ctx, sqlc.OwnerFileSourcesParams{Owner: row.owner, Files: ids})
	if err == nil && len(owned) != len(ids) {
		totals.MessagesWithForeignFiles++
	}
	return err
}

func repairLinkFiles(ctx context.Context, b *BoundStore, row fileRepairRow, updated map[string]*string) error {
	uri := *row.values["uri"]
	link := []app.LinkInput{{URI: uri, Title: row.values["title"], Description: row.values["description"]}}
	matrix := strings.HasPrefix(uri, "mxc://")
	if file := row.values["file_id"]; file != nil && !matrix {
		link[0].File = new(uuid.MustParse(*file))
	}
	if err := b.admitLinkedFiles(ctx, row.owner, link); err != nil {
		return err
	}
	updated["uri"], updated["title"], updated["description"] = &link[0].URI, link[0].Title, link[0].Description
	switch {
	case matrix:
		updated["file_id"] = row.values["file_id"]
	case link[0].File != nil:
		updated["file_id"] = new(link[0].File.String())
	default:
		updated["file_id"] = nil
	}
	return nil
}

func (p fileRepairPlan) save(ctx context.Context, b *BoundStore, row fileRepairRow, updated map[string]*string) (bool, error) {
	sets := make([]string, 0, len(p.carrier.Columns))
	args := []any{row.id}
	condition := p.keyColumn + "=$1::uuid"
	if p.carrier.Table == "entity_attribute" {
		args = append(args, row.secondary)
		condition += " AND c.attribute_type_id=$2::uuid"
	}
	for _, name := range p.carrier.Columns {
		before, after := row.values[name], updated[name]
		if before == nil && after == nil || before != nil && after != nil && *before == *after {
			continue
		}
		column := pgx.Identifier{name}.Sanitize()
		cast := repairColumnType(p.carrier.Table, name)
		sets = append(sets, fmt.Sprintf("%s=$%d::text::%s", column, len(args)+1, cast))
		condition += fmt.Sprintf(" AND c.%s::text IS NOT DISTINCT FROM $%d::text", column, len(args)+2)
		args = append(args, after, before)
	}
	if len(sets) == 0 {
		return false, nil
	}
	result, err := b.db.Exec(ctx, "UPDATE "+pgx.Identifier{p.carrier.Table}.Sanitize()+" c SET "+strings.Join(sets, ",")+" WHERE "+condition, args...)
	if err != nil {
		return false, err
	}
	if result.RowsAffected() != 1 {
		return false, domain.ErrConflict
	}
	if p.carrier.Table == "profile" {
		err = app.EntityChanged(ctx, &transaction{BoundStore: b}, row.owner)
	}
	return true, err
}

func repairColumnType(table, column string) string {
	switch column {
	case "file_id":
		return "uuid"
	case "value":
		if table == "entity_attribute" {
			return "jsonb"
		}
	case "settings", "response_defaults", "answers":
		return "jsonb"
	}
	return "text"
}

func (s *Store) RepairFileReferences(ctx context.Context, files app.InternalFileIngest) (map[string]app.FileReferenceRepairCount, error) {
	if files == nil {
		return nil, domain.ErrUnavailable
	}
	totals := make(map[string]app.FileReferenceRepairCount)
	for _, carrier := range fileref.StorageCarriers() {
		if carrier.Table != "message" {
			totals[carrier.Table] = app.FileReferenceRepairCount{}
		}
		plan := repairPlan(carrier)
		var cursor fileRepairCursor
		for {
			var page []fileRepairRow
			err := writeOnly(ctx, s, func(ctx context.Context, b *BoundStore) (err error) {
				page, err = plan.page(ctx, b, cursor)
				if err != nil {
					return err
				}
				for _, row := range page {
					label := carrier.Table
					if row.channel != "" {
						label += "." + row.channel
					}
					count := totals[label]
					if err := plan.rewrite(ctx, b, row, &count); err != nil {
						return err
					}
					totals[label] = count
				}
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("repair %s: %w", carrier.Table, err)
			}
			if len(page) < fileRepairPage {
				break
			}
			cursor = page[len(page)-1].fileRepairCursor
		}
	}
	return totals, s.repairSnapshots(ctx, files, totals)
}

func (s *Store) repairSnapshots(ctx context.Context, files app.InternalFileIngest, totals map[string]app.FileReferenceRepairCount) error {
	totals["document.excalidraw"], totals["document.richtext"] = app.FileReferenceRepairCount{}, app.FileReferenceRepairCount{}
	for after := uuid.Nil; ; {
		page, err := readValue(ctx, s, func(ctx context.Context, b *BoundStore) ([]sqlc.FileRepairSnapshotsRow, error) {
			return b.q.FileRepairSnapshots(ctx, after)
		})
		if err != nil {
			return err
		}
		for _, row := range page {
			if len(row.Hash) != 32 {
				return domain.ErrInvalid
			}
			raw, err := files.ReadBlob(ctx, [32]byte(row.Hash), row.Size)
			if err != nil {
				return err
			}
			count, err := writeValue(ctx, s, func(ctx context.Context, b *BoundStore) (app.FileReferenceRepairCount, error) {
				return b.repairSnapshot(ctx, files, row, raw)
			})
			if err != nil {
				return fmt.Errorf("repair %s checkpoint %s: %w", row.Kind, row.Owner, err)
			}
			totals["document."+row.Kind] = totals["document."+row.Kind].Add(count)
			after = row.Owner
		}
		if len(page) < fileRepairPage {
			return nil
		}
	}
}

func (s *BoundStore) repairSnapshot(ctx context.Context, files app.InternalFileIngest, row sqlc.FileRepairSnapshotsRow, raw []byte) (app.FileReferenceRepairCount, error) {
	var count app.FileReferenceRepairCount
	snapshot, err := fileref.OpenSnapshot(raw, row.Kind, s.fileOrigin)
	if err != nil {
		return count, err
	}
	defer snapshot.Close()
	copies, err := s.copyTextFiles(fileref.Automated(ctx, &count.ReferencesRemoved), row.Owner, snapshot.Files())
	if err != nil {
		return count, err
	}
	for source, dest := range copies {
		if dest != uuid.Nil && dest != source {
			count.FilesPlaced++
		}
	}
	data, err := snapshot.Rewrite(copies)
	if err != nil || bytes.Equal(data, raw) {
		return count, err
	}
	stage, err := files.Ingest(ctx, app.InternalFileCreate{Bucket: row.Bucket, Creator: app.VerdictActor(ctx),
		Name: row.Name, MIME: row.Mime, Temporary: true}, data)
	if err != nil {
		return count, err
	}
	stored, err := s.q.LegacyFileByID(ctx, stage)
	if err != nil {
		return count, err
	}
	if err := s.replaceFileContent(ctx, sqlc.ReplaceFileContentParams{Hash: stored.ContentHash, Mime: stored.Mime,
		Size: stored.Size, Metadata: stored.ContentMetadata, File: row.File, Previous: row.Hash, ContentOnly: true}); err != nil {
		return count, err
	}
	if _, err := s.q.SaveCollaborationDocument(ctx, sqlc.SaveCollaborationDocumentParams{ID: row.Owner, Version: row.ContentVersion + 1}); err != nil {
		return count, err
	}
	if err := s.q.ClearCollaborationPreview(ctx, row.Owner); err != nil {
		return count, err
	}
	count.CarriersChanged++
	return count, app.EntityChanged(ctx, &transaction{BoundStore: s}, row.Owner)
}
