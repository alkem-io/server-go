package fileref

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"
)

var (
	jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	textURL    = regexp.MustCompile(`(?i)(?:https?://|/|%2f|&(?:#0*47|#x0*2f|sol);)[^\s\v\p{Z}\x{0085}<>"\x60]*`)
)

// Message applies the text walker to the two text-bearing fields of a native message.
func Message(raw []byte, origin string, visit func(uuid.UUID) uuid.UUID) []byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return raw
	}
	rewrite := func(locator Locator) string { return locator.Replace(visit(locator.ID)) }
	changed := false
	for _, name := range []string{"body", "formatted_body"} {
		var value string
		if json.Unmarshal(fields[name], &value) != nil {
			continue
		}
		if updated := plainText(value, []string{origin}, false, rewrite); updated != value {
			fields[name], _ = json.Marshal(updated)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	result, _ := json.Marshal(fields)
	return result
}

// Text walks Markdown destinations, URLs in prose and values in JSON text.
// JSON key strings are structural and are never file references.
func Text(value, origin string, visit func(uuid.UUID) uuid.UUID) string {
	return rewriteText(value, []string{origin}, false, func(locator Locator) string {
		return locator.Replace(visit(locator.ID))
	})
}

// RewriteLegacyText canonicalizes managed URLs from an import source.
func RewriteLegacyText(value string, origins []string, visit func(uuid.UUID) uuid.UUID) string {
	return rewriteText(value, origins, true, func(locator Locator) string {
		return locator.Canonical(visit(locator.ID))
	})
}

func rewriteText(value string, origins []string, legacy bool, rewrite func(Locator) string) string {
	if !strings.Contains(value, "/") && !strings.ContainsAny(value, "%\\&") {
		return value
	}
	if !json.Valid([]byte(value)) {
		return plainText(value, origins, legacy, rewrite)
	}
	var result strings.Builder
	var written int
	for _, token := range jsonString.FindAllStringIndex(value, -1) {
		tail := strings.TrimLeft(value[token[1]:], " \t\n\r")
		if strings.HasPrefix(tail, ":") {
			continue
		}
		var decoded string
		_ = json.Unmarshal([]byte(value[token[0]:token[1]]), &decoded)
		updated := plainText(decoded, origins, legacy, rewrite)
		if updated != decoded {
			encoded, _ := json.Marshal(updated)
			result.WriteString(value[written:token[0]])
			result.Write(encoded)
			written = token[1]
		}
	}
	return finishText(&result, value, written)
}

func plainText(value string, origins []string, legacy bool, rewrite func(Locator) string) string {
	destinations := markdownDestinations(value)
	starts := make([]int, 0, len(destinations))
	for start := range destinations {
		starts = append(starts, start)
	}
	for offset := 0; offset < len(value); {
		match := textURL.FindStringIndex(value[offset:])
		if match == nil {
			break
		}
		start := offset + match[0]
		end := offset + match[1]
		if _, markdown := destinations[start]; !markdown && startsURL(value, start) {
			stop := start + len(strings.TrimRight(value[start:end], ".,;:!?)]}'"))
			if stop > start {
				destinations[start] = textDestination{stop: stop}
				starts = append(starts, start)
			}
		}
		// Adjacent Markdown destinations are recorded independently by the parser.
		offset = end
	}
	slices.Sort(starts)
	var result strings.Builder
	var written int
	for _, start := range starts {
		destination := destinations[start]
		end := destination.stop
		if start < written || !startsURL(value, start) {
			continue
		}
		if locator, ok := parse(value[start:end], origins, destination.markdown, legacy); ok {
			if updated := rewrite(locator); updated != value[start:end] {
				if legacy && updated == "" && destination.markdown {
					start, end, updated = preserveMissingCaption(value, written, start, end)
				}
				result.WriteString(value[written:start])
				result.WriteString(updated)
				written = end
			}
		}
	}
	return finishText(&result, value, written)
}

var inlineCaption = regexp.MustCompile(`!?\[([^\[\]\r\n]*)\]\([ \t\r\n]*<?$`)
var inlineClose = regexp.MustCompile(`^>?(?:[ \t\r\n]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?[ \t\r\n]*\)`)

// Keep the caption of an inline link or image whose parsed destination was refused.
func preserveMissingCaption(value string, written, start, end int) (int, int, string) {
	caption := inlineCaption.FindStringSubmatchIndex(value[written:start])
	closing := inlineClose.FindStringIndex(value[end:])
	if caption != nil && closing != nil {
		return written + caption[0], end + closing[1], value[written+caption[2] : written+caption[3]]
	}
	return start, end, ""
}

func finishText(result *strings.Builder, value string, written int) string {
	if written == 0 {
		return value
	}
	result.WriteString(value[written:])
	return result.String()
}

func startsURL(value string, start int) bool {
	before := value[:start]
	previous, _ := utf8.DecodeLastRuneInString(before)
	if start == 0 || unicode.IsSpace(previous) {
		return true
	}
	if !strings.ContainsRune("\"'<([{=", previous) {
		return false
	}
	if strings.HasSuffix(before, "](") || strings.HasSuffix(before, "](<") {
		prefix := lastToken(beforeMarkdownLabel(before))
		outside := strings.TrimSuffix(prefix, ",")
		url := strings.ToLower(strings.TrimLeft(outside, "\"'<([{"))
		absolute := strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "//")
		return !absolute || strings.HasSuffix(prefix, ",") && !strings.ContainsAny(outside, "?#")
	}
	return !strings.ContainsAny(lastToken(before), "/:")
}

func lastToken(value string) string {
	if boundary := strings.LastIndexFunc(value, unicode.IsSpace); boundary >= 0 {
		_, size := utf8.DecodeRuneInString(value[boundary:])
		return value[boundary+size:]
	}
	return value
}

func beforeMarkdownLabel(value string) string {
	depth := 0
	for i := strings.LastIndexByte(value, ']'); i >= 0; i-- {
		switch value[i] {
		case ']':
			depth++
		case '[':
			depth--
			if depth == 0 {
				return strings.TrimSuffix(value[:i], "!")
			}
		}
	}
	return value
}

type textDestination struct {
	stop     int
	markdown bool
}

// Goldmark supplies source indices for Markdown destinations and their escapes.
func markdownDestinations(value string) map[int]textDestination {
	if !strings.Contains(value, "](") && !strings.Contains(value, "]:") {
		return map[int]textDestination{}
	}
	destinations := map[int]textDestination{}
	_ = ast.Walk(parser.New().Parse([]byte(value)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			var destination text.SingleLineValue
			switch link := node.(type) {
			case *ast.Link:
				destination = link.Destination
			case *ast.Image:
				destination = link.Destination
			}
			if !destination.IsOwned() {
				index := destination.Index()
				destinations[index.Start] = textDestination{stop: index.Stop, markdown: true}
			}
		}
		return ast.WalkContinue, nil
	})
	return destinations
}
