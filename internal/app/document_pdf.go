package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// ErrNoPDFPath is a declared document kind with no PDF path in this code (501; requestSignature answers UNAVAILABLE).
var ErrNoPDFPath = errors.New("document kind has no PDF path")

// DocumentPDFSource is a document's kind, engine, stored content and name, the input of its one PDF path.
type DocumentPDFSource struct {
	DocType, Engine, Name string
	Content               *uuid.UUID
}

type DocumentPDFRepository interface {
	DocumentPDFSource(ctx context.Context, id uuid.UUID) (DocumentPDFSource, error)
}

// DocumentPDFService is the one PDF delivery path per document kind, shared by a reader's download and signing's internal
// entry: code per kind, no declaration. Office and Whiteboard are nil where their service is not
// configured, which answers UNAVAILABLE.
type DocumentPDFService struct {
	Repository DocumentPDFRepository
	Files      interface {
		OpenInternalFile(ctx context.Context, id uuid.UUID) (FileDownload, BlobReader, error)
	}
	Office     func(ctx context.Context, mime string, content io.Reader) (io.ReadCloser, error)
	Whiteboard func(ctx context.Context, document uuid.UUID) (io.ReadCloser, error)
	Memo       func(ctx context.Context, document uuid.UUID) (io.ReadCloser, error)
	Guard      Guard // a reader's READ
}

var pdfSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Download is a reader's PDF of a document of any kind, as legacy's memo download: READ by the evaluator's verdict, a
// document the reader may not read answered as a missing one, the PDF rendered whole and named <slug>-<UTC date>.pdf
// (memo.pdf.download.service.ts:38-46, memo.pdf.controller.ts:38-95, memo.pdf.filename.ts).
func (s *DocumentPDFService) Download(ctx context.Context, id uuid.UUID, now time.Time) ([]byte, string, error) {
	read, err := s.Guard.CheckPrivileges(ctx, VerdictActor(ctx), []uuid.UUID{id}, []credential.Privilege{credential.PrivilegeRead()})
	if err != nil || !read[0] {
		return nil, "", cmp.Or(err, domain.ErrNotFound)
	}
	source, err := s.Repository.DocumentPDFSource(ctx, id)
	pdf, err := s.render(ctx, id, source, err)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = pdf.Close() }()
	body, err := io.ReadAll(pdf)
	slug := strings.Trim(pdfSlug.ReplaceAllString(strings.ToLower(source.Name), "-"), "-")
	slug = strings.TrimRight(slug[:min(len(slug), 80)], "-")
	return body, cmp.Or(slug, "memo") + "-" + now.UTC().Format(time.DateOnly) + ".pdf", err
}

// Render is the document's PDF now: a PDF's stored bytes unchanged, an Office document converted by Collabora, a whiteboard's saved
// scene through collab; a memo's path is not built yet.
func (s *DocumentPDFService) Render(ctx context.Context, id uuid.UUID) (io.ReadCloser, error) {
	source, err := s.Repository.DocumentPDFSource(ctx, id)
	return s.render(ctx, id, source, err)
}

func (s *DocumentPDFService) render(ctx context.Context, id uuid.UUID, source DocumentPDFSource, err error) (io.ReadCloser, error) {
	live, collab := map[string]func(context.Context, uuid.UUID) (io.ReadCloser, error){"excalidraw": s.Whiteboard, "richtext": s.Memo}[source.DocType]
	switch {
	case err != nil:
		return nil, err
	case live != nil:
		return rendered(live(ctx, id))
	case !collab && source.Engine != "wopi":
		return nil, fmt.Errorf("%s: %w", source.DocType, ErrNoPDFPath)
	case collab || source.DocType != "pdf" && s.Office == nil:
		return nil, fmt.Errorf("document PDF %s: no renderer: %w", source.DocType, domain.ErrUnavailable)
	case source.Content == nil:
		return nil, domain.ErrNotFound // an Office document without content has nothing to render
	}
	file, content, err := s.Files.OpenInternalFile(ctx, *source.Content)
	if err != nil {
		return nil, err
	}
	stored := NewVerifiedFileReader(content, file.Hash, file.Size) // a warm cache hit is not checked by its open
	if source.DocType == "pdf" {
		return struct {
			io.Reader
			io.Closer
		}{stored, content}, nil
	}
	defer func() { _ = content.Close() }()
	return rendered(s.Office(ctx, file.MIME, stored))
}

// rendered passes a renderer's answer; its failure other than an unknown document or legacy's refusal is UNAVAILABLE.
func rendered(pdf io.ReadCloser, err error) (io.ReadCloser, error) {
	if err != nil && !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrUnavailable) && !errors.Is(err, ErrValidation) {
		err = fmt.Errorf("document PDF: %w: %w", domain.ErrUnavailable, err)
	}
	return pdf, err
}
