package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf16"

	"github.com/go-chi/chi/v5"
	gofastcore "github.com/go-fast-docs/go-fast-core"
	gofastodf "github.com/go-fast-docs/go-fast-odf"
	gofastooxml "github.com/go-fast-docs/go-fast-ooxml"
	gofastrtf "github.com/go-fast-docs/go-fast-rtf"
	"github.com/mgilbir/pdf0"

	"github.com/alkem-io/server-go/internal/app"
)

const searchSourceLimit = 15 << 20 // Legacy SEARCH_COLLABORA_DOCUMENT_MAX_SOURCE_SIZE default.
// searchTextLimit is legacy's CONTENT_FIELD_SIZE_LIMIT in legacy's unit, UTF-16 code units, which is also how
// Elasticsearch counts toward its highlight ceiling of the same size.
const searchTextLimit = 1_000_000
const searchDecodedLimit = 64 << 20
const searchExtractedLimit = 8 << 20

var searchFormats = map[string]string{
	"application/pdf": "pdf",
	"text/csv":        "csv",
	"application/rtf": "rtf",
	"text/rtf":        "rtf",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   "docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         "xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "pptx",
	"application/vnd.oasis.opendocument.text":                                   "odt",
	"application/vnd.oasis.opendocument.spreadsheet":                            "ods",
	"application/vnd.oasis.opendocument.presentation":                           "odp",
}

func (h *legacyHandler) documentSearchText(w http.ResponseWriter, r *http.Request) {
	media, _, _ := mime.ParseMediaType(r.URL.Query().Get("mime"))
	format := searchFormats[media]
	if format == "" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	raw, err := hex.DecodeString(chi.URLParam(r, "hash"))
	if err != nil || len(raw) != 32 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	file, err := h.store.LegacyBlobByHash(ctx, [32]byte(raw))
	if err != nil {
		h.readError(w, err, "blob not found")
		return
	}
	if file.Size > searchSourceLimit {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	_, reader, err := h.download.OpenInternalBlob(ctx, file, "")
	if err != nil {
		h.readError(w, err, "blob not found")
		return
	}
	defer func() { _ = reader.Close() }()
	body, err := io.ReadAll(app.NewVerifiedFileReader(reader, file.Hash, file.Size))
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	result, err := extractSearchText(ctx, format, body)
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, clipSearchText(result))
}

// clipSearchText keeps the leading searchTextLimit code units without splitting a character.
func clipSearchText(text string) string {
	units := 0
	for i, r := range text {
		if units += utf16.RuneLen(r); units > searchTextLimit {
			return text[:i]
		}
	}
	return text
}

func extractSearchText(ctx context.Context, format string, body []byte) (string, error) {
	source := bytes.NewReader(body)
	if format == "pdf" {
		document, err := pdf0.ReadContext(ctx, source, source.Size(),
			pdf0.WithMaxDecodedStreamBytes(searchDecodedLimit), pdf0.WithMaxDecodedContentBytes(searchDecodedLimit),
			pdf0.WithMaxObjectStreamBytes(searchDecodedLimit), pdf0.WithMaxContentStreamBytes(searchExtractedLimit),
			pdf0.WithMaxWork(searchExtractedLimit))
		if err != nil {
			return "", err
		}
		text, err := document.ExtractTextContext(ctx)
		if len(text) > searchExtractedLimit {
			return "", pdf0.ErrResourceLimit
		}
		return text, err
	}
	if format == "csv" {
		return searchCSVText(source)
	}
	options := &gofastcore.Options{Images: gofastcore.ImagesNone, Limits: gofastcore.Limits{
		MaxInputBytes: searchSourceLimit, MaxDecodedBytes: searchDecodedLimit, MaxTextBytes: searchExtractedLimit, MaxParts: 1024,
	}}
	extract := gofastooxml.Extract
	switch format {
	case "rtf":
		extract = gofastrtf.Extract
	case "odt", "ods", "odp":
		extract = gofastodf.Extract
	}
	document, err := extract(ctx, source, source.Size(), options)
	if err != nil {
		return "", err
	}
	if document.Source.Format != format {
		return "", errors.New("search document format differs from the admitted MIME")
	}
	var text strings.Builder
	for _, part := range document.Parts {
		if part.Kind == gofastcore.PartSheet || part.Kind == gofastcore.PartSlide {
			text.WriteString(part.Name)
			text.WriteByte(' ')
		}
	}
	err = document.WriteText(&text, nil)
	return text.String(), err
}

func searchCSVText(raw io.Reader) (string, error) {
	reader := csv.NewReader(raw)
	reader.FieldsPerRecord = -1
	var text strings.Builder
	for text.Len() <= 3*searchTextLimit { // a code unit takes at most three bytes
		fields, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		text.WriteString(strings.Join(fields, " "))
		text.WriteByte(' ')
	}
	return text.String(), nil
}
