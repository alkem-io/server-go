package files

import (
	"context"
	_ "embed"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

//go:embed documents_source.sql
var documentsSourceSQL string

//go:embed documents_prepare.sql
var documentsPrepareSQL string

//go:embed documents_refs.sql
var documentsRefsSQL string

//go:embed documents_write.sql
var documentsWriteSQL string

func readDocumentRefs(ctx context.Context, source, target pgx.Tx) ([]reference, error) {
	var payload []byte
	if err := source.QueryRow(ctx, documentsSourceSQL).Scan(&payload); err != nil {
		return nil, err
	}
	if _, err := target.Exec(ctx, documentsPrepareSQL, pgx.QueryExecModeSimpleProtocol, string(payload)); err != nil {
		return nil, err
	}
	var refs []reference
	err := target.QueryRow(ctx, documentsRefsSQL).Scan(&refs)
	return refs, err
}

func publishInlineBodies(ctx context.Context, target pgx.Tx, store *importStorage) ([]file, []reference, error) {
	rows, err := target.Query(ctx, `SELECT s.document_id,entity_bucket(s.document_id),e.created_by,e.created_at,s.content
 FROM import_document_bytes s JOIN entity e ON e.id=s.document_id ORDER BY s.document_id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var files []file
	var refs []reference
	for rows.Next() {
		var owner, bucket, creator uuid.UUID
		var created time.Time
		var content []byte
		if err := rows.Scan(&owner, &bucket, &creator, &created, &content); err != nil {
			return nil, nil, err
		}
		id, err := uuid.NewV7()
		if err != nil {
			return nil, nil, err
		}
		size := int64(len(content))
		hash, err := store.publishBytes(ctx, content)
		if err != nil {
			return nil, nil, err
		}
		version := 1
		files = append(files, file{ID: id, Bucket: bucket, Creator: &creator, CreatedAt: created,
			Name: "snapshot", MIME: "application/octet-stream", Hash: hash, Size: size})
		refs = append(refs, reference{ID: owner, Owner: owner, Bucket: bucket, File: &id, Creator: &creator,
			Slot: "version", Order: &version, CreatedAt: created})
	}
	return files, refs, rows.Err()
}
