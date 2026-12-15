package main

import (
	"bytes"
	"context"
	"errors"

	"github.com/mgilbir/pdf0"

	"github.com/alkem-io/server-go/internal/app"
)

func checkStoredSigningPDF(ctx context.Context, pdf []byte) error {
	doc, err := pdf0.ReadContext(ctx, bytes.NewReader(pdf), int64(len(pdf)))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || doc.Locked() {
		return &app.ValidationError{
			Message: "This PDF could not be read for signing.",
			Cause:   errors.Join(app.ErrValidation, err),
		}
	}
	catalog := doc.ResolveDict(doc.Trailer.Get("Root"))
	perms := doc.ResolveDict(catalog.Get("Perms"))
	certification := doc.ResolveDict(perms.Get("DocMDP"))
	if filledPDFSignature(doc, certification) {
		references, _ := doc.Resolve(certification.Get("Reference")).(pdf0.Array)
		for _, reference := range references {
			transform := doc.ResolveDict(reference)
			if doc.Resolve(transform.Get("TransformMethod")) == pdf0.Name("DocMDP") {
				params := doc.ResolveDict(transform.Get("TransformParams"))
				if doc.Resolve(params.Get("P")) == pdf0.Integer(1) {
					return app.PDFCertifiedNoChanges
				}
			}
		}
		return app.PDFCosigningNotAvailable
	}
	for _, entry := range doc.Objects {
		if entry == nil {
			continue
		}
		dict, _ := entry.Value.(*pdf0.Dictionary)
		if filledPDFSignature(doc, dict) || filledPDFSignature(doc, doc.ResolveDict(dict.Get("V"))) {
			return app.PDFCosigningNotAvailable
		}
	}
	return nil
}

func filledPDFSignature(doc *pdf0.Document, dict *pdf0.Dictionary) bool {
	kind, _ := doc.Resolve(dict.Get("Type")).(pdf0.Name)
	if kind != "" && kind != "Sig" && kind != "DocTimeStamp" {
		return false
	}
	byteRange, _ := doc.Resolve(dict.Get("ByteRange")).(pdf0.Array)
	contents, _ := doc.Resolve(dict.Get("Contents")).(pdf0.String)
	return len(byteRange) >= 4 && len(bytes.Trim(contents.Value, "\x00")) != 0
}
