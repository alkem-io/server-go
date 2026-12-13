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
	changed := false
	for _, name := range []string{"body", "formatted_body"} {
		var value string
		if json.Unmarshal(fields[name], &value) != nil {
			continue
		}
		if updated := plainText(value, origin, visit); updated != value {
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
	if !strings.Contains(value, "/") && !strings.ContainsAny(value, "%\\&") {
		return value
	}
	if !json.Valid([]byte(value)) {
		return plainText(value, origin, visit)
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
		updated := plainText(decoded, origin, visit)
		if updated != decoded {
			encoded, _ := json.Marshal(updated)
			result.WriteString(value[written:token[0]])
			result.Write(encoded)
			written = token[1]
		}
	}
	return finishText(&result, value, written)
}

func plainText(value, origin string, visit func(uuid.UUID) uuid.UUID) string {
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
				destinations[start] = stop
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
		end := destinations[start]
		if start < written || !startsURL(value, start) {
			continue
		}
		if locator, ok := Parse(value[start:end], origin); ok {
			if id := visit(locator.ID); id != locator.ID {
				result.WriteString(value[written:start])
				result.WriteString(locator.Replace(id))
				written = end
			}
		}
	}
	return finishText(&result, value, written)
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
	if boundary := strings.LastIndexFunc(before, unicode.IsSpace); boundary >= 0 {
		_, size := utf8.DecodeRuneInString(before[boundary:])
		before = before[boundary+size:]
	}
	if strings.HasSuffix(before, "](") || strings.HasSuffix(before, "](<") {
		absolute := strings.Contains(before, "://") || strings.HasPrefix(strings.TrimLeft(before, "\"'<([{"), "//")
		if !absolute || strings.Contains(before, ")[") {
			return true
		}
		prefix, _, adjacent := strings.Cut(before, ",[")
		return adjacent && !strings.ContainsAny(prefix, "?#")
	}
	return !strings.ContainsAny(before, "/:")
}

// Goldmark's source indices let copies rewrite only the URL bytes, even when adjacent links have different origins.
func markdownDestinations(value string) map[int]int {
	if !strings.Contains(value, "](") && !strings.Contains(value, "]:") {
		return map[int]int{}
	}
	destinations := map[int]int{}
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
				destinations[index.Start] = index.Stop
			}
		}
		return ast.WalkContinue, nil
	})
	return destinations
}
