package http

import (
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gabriel-vasile/mimetype"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

// The serving shell is file-service's (internal/adapter/inbound/http public_handler.go, reference_content.go, response.go,
// middleware.go at e1f7f37), lifted into the root module over the canonical adapters (parity-download §(3)): the core
// verdict, the carrier filename, the SHA-256 ETag, Cache-Control private and the verified byte cache replace its document
// row, auth port and storage port; its active-content deny-list, header encoding, conditional short-circuit, rolling write
// deadlines and abort on truncation stay.

// activeContentMIME is the non-XML part of the deny-list of content types served with Content-Disposition: attachment. With
// nosniff on every response the browser renders strictly by the declared type, so forcing exactly the types a browser
// renders or scripts from (HTML, the XML family, the MHTML web-archive types) to download is complete for stored XSS, and
// everything else stays inline as the legacy preview UX.
var activeContentMIME = map[string]bool{
	"text/html":                 true,
	"text/xsl":                  true,
	"message/rfc822":            true,
	"multipart/related":         true,
	"application/x-mimearchive": true,
}

// xmlMIMESuffix is RFC 6839's structured-syntax suffix: a browser routes every `*+xml` type through its XML parser, where an
// xml-stylesheet processing instruction can load script, so the whole family is active content.
const xmlMIMESuffix = "+xml"

// xmlMIMEBases are the XML family roots that carry no suffix (RFC 7303).
var xmlMIMEBases = map[string]bool{
	"application/xml": true,
	"text/xml":        true,
}

// isActiveContentMIME reports whether a stored type must be forced to download; the XML family is matched by suffix, never
// enumerated, after normalization.
func isActiveContentMIME(mimeType string) bool {
	normalized := app.NormalizeMIME(mimeType)
	if strings.HasSuffix(normalized, xmlMIMESuffix) || xmlMIMEBases[normalized] {
		return true
	}
	return activeContentMIME[normalized]
}

// rfc8187AttrChars is the non-alphanumeric part of RFC 8187's attr-char set: no quote, backslash, semicolon, CR or LF.
const rfc8187AttrChars = "!#$&+-.^_`|~"

const upperhex = "0123456789ABCDEF"

// contentDisposition is file-service's attachmentDisposition, extended to a named inline disposition: the
// name is caller-influenced data going into a header, so it is sanitized, not merely escaped. filename= keeps printable
// ASCII minus quote, backslash, semicolon and slash; filename* carries the exact UTF-8 name percent-encoded down to
// attr-char. A blank name yields the bare disposition.
func contentDisposition(disposition, name string) string {
	if strings.TrimSpace(name) == "" {
		return disposition
	}
	return disposition + `; filename="` + asciiFilename(name) + `"; filename*=UTF-8''` + rfc8187Encode(name)
}

func asciiFilename(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := range len(name) {
		c := name[i]
		switch {
		case c < 0x20 || c >= 0x7f, c == '"', c == '\\', c == ';', c == '/':
			b.WriteByte('_')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func rfc8187Encode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			strings.IndexByte(rfc8187AttrChars, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperhex[c>>4])
		b.WriteByte(upperhex[c&0x0f])
	}
	return b.String()
}

// applyServeHardening writes the headers the 200 and the 304 share, so a cache that refreshes its stored headers from a
// 304 keeps the same hardening: nosniff, the disposition with the occurrence's name, Cache-Control private and the ETag.
func applyServeHardening(w http.ResponseWriter, file app.FileDownload) {
	disposition := "inline"
	if isActiveContentMIME(file.MIME) {
		disposition = "attachment"
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", contentDisposition(disposition, downloadName(file)))
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", fileETag(file))
}

// downloadName is the occurrence's public name with its extension; no occurrence, no name.
func downloadName(file app.FileDownload) string {
	if file.Name == "" {
		return ""
	}
	extension := file.Extension
	if extension == "" && file.DetectExtension {
		if detected := mimetype.Lookup(file.MIME); detected != nil {
			extension = detected.Extension()
		}
	}
	return file.Name + extension
}

func fileETag(file app.FileDownload) string {
	suffix := ""
	if file.SizeLevel != "" {
		suffix = "-" + file.SizeLevel
	}
	return `"` + hex.EncodeToString(file.Hash[:]) + suffix + `"`
}

// revalidationHash converts only the exact form emitted by fileETag. ServeContent still handles other validators.
func revalidationHash(value string) *[32]byte {
	var hash [32]byte
	if len(value) != hex.EncodedLen(len(hash))+2 || value[0] != '"' || value[len(value)-1] != '"' {
		return nil
	}
	if _, err := hex.Decode(hash[:], []byte(value[1:len(value)-1])); err != nil || value != fileETag(app.FileDownload{Hash: hash}) {
		return nil
	}
	return &hash
}

// notModified is file-service's conditional short-circuit: a revalidation naming the current ETag is answered 304 with
// the shared hardening, no byte having been opened.
func notModified(w http.ResponseWriter, file app.FileDownload) {
	applyServeHardening(w, file)
	w.WriteHeader(http.StatusNotModified)
}

// serveDownloadedFile streams authorized, verified bytes with Range support. A backend read fault after the status line went
// out is a truncation HTTP cannot retract, so it is logged on the request's logger and the connection aborted rather than
// passing for a clean end; a client that went away is not logged. Each chunk refreshes the write-idle window (file-service
// streamBlob).
func serveDownloadedFile(w http.ResponseWriter, r *http.Request, file app.FileDownload, reader app.BlobReader) {
	defer func() { _ = reader.Close() }()
	w.Header().Set("Content-Type", file.MIME)
	applyServeHardening(w, file)
	guard := newWriteIdleGuard(w, responseWriteIdleTimeout)
	defer guard.close()
	served := &servedBlob{BlobReader: reader, guard: guard}
	http.ServeContent(w, r, "", time.Time{}, served)
	if served.err != nil {
		app.RequestLogger(r.Context()).Warn("blob stream truncated by a backend read fault, aborting the connection",
			zap.Error(served.err))
		panic(http.ErrAbortHandler)
	}
}

// servedBlob is file-service's readErrCapture and writeDeadlineReader over a seekable blob: it records a backend read
// fault, which io.Copy would conflate with a client write failure, and refreshes the write-idle window after each read.
type servedBlob struct {
	app.BlobReader
	guard *writeIdleGuard
	err   error
}

func (s *servedBlob) Read(p []byte) (int, error) {
	n, err := s.BlobReader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	if n > 0 {
		s.guard.refresh()
	}
	return n, err
}

const responseWriteIdleTimeout = 30 * time.Second

// ResponseWriteDeadline is file-service's rolling write-idle deadline for every response: it arms lazily on the first
// WriteHeader or Write, so an upload is never limited while its body is read, and each write refreshes the window instead of
// an absolute request deadline.
func ResponseWriteDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dw := &deadlineWriter{ResponseWriter: w, controller: http.NewResponseController(w), idle: responseWriteIdleTimeout}
		next.ServeHTTP(dw, r)
		// only after a normal return: a panic must reach the recoverer before net/http commits an implicit 200
		dw.finish()
	})
}

type deadlineWriter struct {
	http.ResponseWriter
	controller  *http.ResponseController
	idle        time.Duration
	armed       bool
	unsupported bool
}

func (w *deadlineWriter) WriteHeader(code int) {
	w.refresh()
	w.ResponseWriter.WriteHeader(code)
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.refresh()
	return w.ResponseWriter.Write(p)
}

// Unwrap lets nested ResponseControllers reach the transport.
func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *deadlineWriter) refresh() {
	if w.unsupported {
		return
	}
	if err := w.controller.SetWriteDeadline(time.Now().Add(w.idle)); err != nil {
		w.unsupported = true
		return
	}
	w.armed = true
}

// finish bounds net/http's final buffered flush before clearing the deadline.
func (w *deadlineWriter) finish() {
	w.refresh()
	_ = w.controller.Flush()
	if w.armed {
		_ = w.controller.SetWriteDeadline(time.Time{})
	}
}

// writeIdleGuard gives a streamed body a fresh write window per chunk; a transport without deadlines still streams.
type writeIdleGuard struct {
	rc        *http.ResponseController
	idle      time.Duration
	supported bool
}

func newWriteIdleGuard(w http.ResponseWriter, idle time.Duration) *writeIdleGuard {
	g := &writeIdleGuard{rc: http.NewResponseController(w), idle: idle}
	if err := g.rc.SetWriteDeadline(time.Now().Add(idle)); err == nil {
		g.supported = true
	}
	return g
}

func (g *writeIdleGuard) refresh() {
	if g.supported {
		_ = g.rc.SetWriteDeadline(time.Now().Add(g.idle))
	}
}

func (g *writeIdleGuard) close() {
	if g.supported {
		_ = g.rc.SetWriteDeadline(time.Time{})
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
