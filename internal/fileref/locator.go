// Package fileref enumerates and rewrites managed file locators in saved content.
package fileref

import (
	"html"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/yuin/goldmark/v2/util"
)

const Prefix = "/api/files/"

// Locator holds the source bytes and the span of their file ID.
type Locator struct {
	ID          uuid.UUID
	source      string
	start, stop int
	pathEnd     int
	legacy      bool
	occurrences []sourceSpan
}

type sourceSpan struct{ start, stop int }

// Parse recognizes the served file address. Absolute addresses must belong to origin.
func Parse(value, origin string) (Locator, bool) {
	return parse(value, []string{origin}, false, false)
}

func parse(value string, origins []string, markdown, allowLegacyDocumentPath bool) (Locator, bool) {
	decoded, positions := decodeReference(value, markdown)
	end := strings.IndexAny(decoded, "?#")
	if end < 0 {
		end = len(decoded)
	}
	// Network paths and raw backslashes can change browser authority before path resolution.
	if strings.HasPrefix(decoded[:end], "//") || strings.ContainsRune(decoded[:end], '\\') {
		return Locator{}, false
	}
	address, err := url.Parse(decoded)
	if err != nil || address.Opaque != "" || address.User != nil {
		return Locator{}, false
	}
	if (address.IsAbs() || address.Host != "") &&
		!slices.ContainsFunc(origins, func(origin string) bool { return matchesOrigin(address, origin) }) {
		return Locator{}, false
	}
	id, legacy, ok := pathID(address.Path, allowLegacyDocumentPath)
	if !ok {
		return Locator{}, false
	}
	start, stop := lastPathSegment(address.Path)
	stop = escapedOffset(decoded, end, len(address.Path)-stop)
	start = escapedOffset(decoded, end, len(address.Path)-start)
	return Locator{ID: id, source: value, start: sourceOffset(positions, start), stop: sourceOffset(positions, stop),
		pathEnd: sourceOffset(positions, end), legacy: legacy, occurrences: occurrenceSelectors(decoded, positions, end)}, true
}

func sourceOffset(positions []int, index int) int {
	if positions != nil {
		return positions[index]
	}
	return index
}

// A copied ID names its own file row. Its source occurrence selectors no longer apply.
func occurrenceSelectors(decoded string, positions []int, query int) []sourceSpan {
	if query == len(decoded) || decoded[query] != '?' {
		return nil
	}
	text, _, _ := strings.Cut(decoded[query+1:], "#")
	end := query + 1 + len(text)
	var spans []sourceSpan
	var kept bool
	for start := query + 1; start <= end; {
		part, _, _ := strings.Cut(decoded[start:end], "&")
		stop := start + len(part)
		if isOccurrenceSelector(part) {
			span := sourceSpan{start, stop}
			if kept {
				span.start--
			} else if stop < end {
				span.stop++
			}
			spans = append(spans, sourceSpan{sourceOffset(positions, span.start), sourceOffset(positions, span.stop)})
		} else {
			kept = true
		}
		start = stop + 1
	}
	if !kept && len(spans) > 0 {
		return []sourceSpan{{sourceOffset(positions, query), sourceOffset(positions, end)}}
	}
	return spans
}

func isOccurrenceSelector(part string) bool {
	name, _, _ := strings.Cut(part, "=")
	name, err := url.QueryUnescape(name)
	return err == nil && (name == "owner" || name == "slot")
}

func pathID(value string, allowLegacyDocumentPath bool) (uuid.UUID, bool, bool) {
	if !strings.HasPrefix(value, "/") {
		return uuid.Nil, false, false
	}
	cleaned := path.Clean(value)
	suffix, modern := strings.CutPrefix(cleaned, Prefix)
	ok := modern
	if !modern {
		suffix, ok = strings.CutPrefix(cleaned, "/api/private/rest/storage/document/")
	}
	if !ok && allowLegacyDocumentPath {
		suffix, ok = strings.CutPrefix(cleaned, "/document/")
	}
	if !ok {
		return uuid.Nil, false, false
	}
	id, err := uuid.Parse(suffix)
	return id, !modern, err == nil && id != uuid.Nil
}

// lastPathSegment finds the source position of the final surviving segment after dot-segment resolution.
func lastPathSegment(value string) (start, stop int) {
	var omitted int
	for stop = len(value); stop > 0; stop = start - 1 {
		start = strings.LastIndexByte(value[:stop], '/') + 1
		switch value[start:stop] {
		case "", ".":
		case "..":
			omitted++
		default:
			if omitted == 0 {
				return start, stop
			}
			omitted--
		}
	}
	return 0, 0
}

// escapedOffset walks backwards from the end of the validated path to account for percent escapes.
func escapedOffset(value string, end, back int) int {
	for range back {
		if end >= 3 && value[end-3] == '%' {
			end -= 3
		} else {
			end--
		}
	}
	return end
}

var characterReference = regexp.MustCompile(`^&(?:#[0-9]+|#[xX][0-9a-fA-F]+|[a-zA-Z][a-zA-Z0-9]+);`)

// decodeReference maps each recognized byte back to its source position. The decoded text is never written.
func decodeReference(value string, markdown bool) (string, []int) {
	if !strings.Contains(value, "&") && (!markdown || !strings.Contains(value, `\`)) {
		return value, nil
	}
	var decoded strings.Builder
	positions := make([]int, 0, len(value)+1)
	for i := 0; i < len(value); {
		part, size := referenceByte(value[i:], markdown)
		decoded.WriteString(part)
		for range len(part) {
			positions = append(positions, i)
		}
		i += size
	}
	return decoded.String(), append(positions, len(value))
}

func referenceByte(value string, markdown bool) (string, int) {
	if markdown && value[0] == '\\' && len(value) > 1 && util.IsPunct(value[1]) {
		return value[1:2], 2
	}
	if value[0] == '&' {
		if entity := characterReference.FindString(value); entity != "" {
			return html.UnescapeString(entity), len(entity)
		}
	}
	return value[:1], 1
}

func matchesOrigin(address *url.URL, origin string) bool {
	local, err := url.Parse(origin)
	if err != nil || local.Host == "" {
		return false
	}
	return strings.EqualFold(address.Scheme, local.Scheme) &&
		strings.EqualFold(address.Hostname(), local.Hostname()) && port(address) == port(local)
}

// ParseAsset also accepts a bare file UUID in a field declared to hold an asset.
func ParseAsset(value, origin string) (Locator, bool) {
	return parseAsset(value, []string{origin}, false)
}

// ParseLegacyAsset parses a declared asset field from an import source.
func ParseLegacyAsset(value string, origins []string) (Locator, bool) {
	return parseAsset(value, origins, true)
}

func parseAsset(value string, origins []string, legacy bool) (Locator, bool) {
	if legacy || len(value) == 36 {
		if id, err := uuid.Parse(value); err == nil && id != uuid.Nil {
			return Locator{ID: id, source: value, stop: len(value), pathEnd: len(value)}, true
		}
	}
	return parse(value, origins, false, legacy)
}

func (l Locator) Replace(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	if id == l.ID {
		return l.source
	}
	return l.source[:l.start] + id.String() + l.tail(id, l.stop)
}

// Link writes a legacy occurrence directly on the current serving route.
func (l Locator) Link(id uuid.UUID) string {
	if l.legacy {
		return l.Canonical(id)
	}
	return l.Replace(id)
}

// Canonical addresses the destination through the current root-relative file route.
func (l Locator) Canonical(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return Prefix + id.String() + l.tail(id, l.pathEnd)
}

func (l Locator) tail(id uuid.UUID, start int) string {
	if id == l.ID || len(l.occurrences) == 0 {
		return l.source[start:]
	}
	var result strings.Builder
	next := start
	for _, span := range l.occurrences {
		result.WriteString(l.source[next:span.start])
		next = span.stop
	}
	result.WriteString(l.source[next:])
	return result.String()
}

func port(address *url.URL) string {
	if actual := address.Port(); actual != "" {
		return actual
	}
	if strings.EqualFold(address.Scheme, "https") {
		return "443"
	}
	return "80"
}

// IDs collects distinct file IDs in visit order.
func IDs(visit func(func(uuid.UUID) uuid.UUID)) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	visit(func(id uuid.UUID) uuid.UUID {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
		return id
	})
	return ids
}

// Mapped rewrites admitted locators and removes explicitly rejected copies.
func Mapped(copies map[uuid.UUID]uuid.UUID) func(uuid.UUID) uuid.UUID {
	return func(id uuid.UUID) uuid.UUID {
		if destination, ok := copies[id]; ok {
			return destination
		}
		return id
	}
}
