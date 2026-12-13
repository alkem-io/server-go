package files

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/domain"
)

const urlSpace = `\s\v\p{Z}\x{85}`

var managedFileURL = regexp.MustCompile(`(?i)(?:https?://[^/` + urlSpace +
	`?#<>"'()]+)?/(?:api/files|api/private/rest/storage/document|document)/[^/` + urlSpace +
	`?#<>"'().,;!\x60\[\]{}]+(?:[?#][^` + urlSpace + `<>"'()\x60]*)?`)

// Require an authority separator or a known opaque URI scheme to avoid treating prose labels as URLs.
var absoluteTextURLStart = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://|//|(?:mailto|tel|data|urn):)`)

var missingMarkdownLink = regexp.MustCompile(`!?\[([^\[\]\r\n]*)\]\(<?$`)
var markdownLinkEnd = regexp.MustCompile(`^>?(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?\)`)

// A file locator is a local route (or one of the configured legacy origins). Bare identifiers only have
// meaning inside a typed file carrier. A foreign URL with the same path remains an external link.
func managedFileID(value string, bare bool, origins []string) (uuid.UUID, bool) {
	if bare {
		if id, err := uuid.Parse(value); err == nil {
			return id, true
		}
	}
	u, err := url.Parse(value)
	if err != nil {
		return uuid.Nil, false
	}
	local := strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//")
	if !local && (u.Host == "" || u.User != nil || !slices.Contains(origins, u.Scheme+"://"+u.Host)) {
		return uuid.Nil, false
	}
	for _, prefix := range []string{"/api/files/", "/api/private/rest/storage/document/", "/document/"} {
		if segment, ok := strings.CutPrefix(u.EscapedPath(), prefix); ok {
			id, err := domain.ParseFilePathID(segment)
			return id, err == nil
		}
	}
	return uuid.Nil, false
}

func mapContentText(value string, typed bool, origins []string, mapID func(uuid.UUID) uuid.UUID) string {
	if typed {
		if id, ok := managedFileID(value, true, origins); ok {
			return rehomeTextLocator(value, mapID(id))
		}
	}
	var out strings.Builder
	end := 0
	for _, span := range contentLocatorSpans(value) {
		start := span[0]
		if start < end {
			continue
		}
		if start > 0 {
			before, _ := utf8.DecodeLastRuneInString(value[:start])
			if !unicode.IsSpace(before) && !strings.ContainsRune("<>\"'([{=\x60", before) {
				continue
			}
		}
		locator := value[start:span[1]]
		id, ok := managedFileID(locator, false, origins)
		if !ok {
			continue
		}
		destination := mapID(id)
		replacement := rehomeTextLocator(locator, destination)
		stop := span[1]
		if destination == uuid.Nil {
			before := missingMarkdownLink.FindStringSubmatchIndex(value[end:start])
			after := markdownLinkEnd.FindStringIndex(value[stop:])
			if before != nil && after != nil {
				replacement = value[end+before[2] : end+before[3]]
				start = end + before[0]
				stop += after[1]
			}
		}
		out.WriteString(value[end:start])
		out.WriteString(replacement)
		end = stop
	}
	if end == 0 {
		return value
	}
	out.WriteString(value[end:])
	return out.String()
}

// A local-looking path inside an absolute URL's query or fragment belongs to that URL.
func contentLocatorSpans(value string) [][]int {
	spans := managedFileURL.FindAllStringIndex(value, -1)
	if len(spans) == 0 {
		return nil
	}
	urlStarts := absoluteTextURLStart.FindAllStringIndex(value, -1)
	absoluteEnd := 0
	kept := spans[:0]
	for _, span := range spans {
		for len(urlStarts) > 0 && urlStarts[0][0] < span[0] {
			prefix := urlStarts[0]
			urlStarts = urlStarts[1:]
			if prefix[0] >= absoluteEnd {
				absoluteEnd = prefix[1] + textURLLength(value[prefix[1]:])
			}
		}
		if span[0] >= absoluteEnd {
			kept = append(kept, span)
		}
	}
	return kept
}

// A closing parenthesis ends a Markdown destination unless it balances one inside the URL.
func textURLLength(value string) int {
	depth := 0
	for i, r := range value {
		if unicode.IsSpace(r) {
			return i
		}
		switch r {
		case '<', '>', '"', '\'', '\x60':
			return i
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return len(value)
}

func rehomeTextLocator(locator string, file uuid.UUID) string {
	if file == uuid.Nil {
		return ""
	}
	suffix := ""
	if at := strings.IndexAny(locator, "?#"); at >= 0 {
		suffix = locator[at:]
	}
	return "/api/files/" + file.String() + suffix
}

type uriInput struct {
	family, value string
	owner, id     uuid.UUID
	encoded       bool
	paths         []byte
}

func readURIInputs(ctx context.Context, target pgx.Tx, filter string) ([]uriInput, error) {
	rows, err := target.Query(ctx, `SELECT family,value,owner,id,encoded,uri_paths FROM import_uri_inputs `+filter)
	if err != nil {
		return nil, err
	}
	var result []uriInput
	var input uriInput
	_, err = pgx.ForEachRow(rows, []any{&input.family, &input.value, &input.owner, &input.id, &input.encoded, &input.paths}, func() error {
		result = append(result, input)
		return nil
	})
	return result, err
}

// JSON is walked as values. Only registry URI paths also accept a bare file ID; other UUID-valued fields
// can be unrelated entity references. An array or object nested in a URI field inherits its type.
func mapURIInput(input uriInput, origins []string, mapID func(uuid.UUID) uuid.UUID) (string, error) {
	if !input.encoded {
		return mapContentText(input.value, input.family == "link", origins, mapID), nil
	}
	typed, err := typedURIPaths(input)
	if err != nil {
		return "", err
	}
	var root any
	decoder := json.NewDecoder(strings.NewReader(input.value))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return "", err
	}
	changed := false
	var walk func(any, string, bool) any
	walk = func(value any, path string, isURI bool) any {
		isURI = isURI || typed[path]
		switch node := value.(type) {
		case string:
			result := mapContentText(node, isURI, origins, mapID)
			changed = changed || result != node
			return result
		case map[string]any:
			for key, child := range node {
				field := key
				if path != "" {
					field = path + "." + key
				}
				node[key] = walk(child, field, isURI)
			}
		case []any:
			for i, child := range node {
				node[i] = walk(child, path, isURI)
			}
		}
		return value
	}
	root = walk(root, "", false)
	if !changed {
		return input.value, nil
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(root); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func typedURIPaths(input uriInput) (map[string]bool, error) {
	var paths []struct{ Path, Kind string }
	if err := json.Unmarshal(input.paths, &paths); err != nil {
		return nil, err
	}
	typed := make(map[string]bool)
	for _, entry := range paths {
		if entry.Kind == "uri" {
			path := entry.Path
			if input.family == "choice" {
				path = "settings." + path
			}
			typed[path] = true
		}
	}
	return typed, nil
}

func readContentUses(ctx context.Context, target pgx.Tx, origins []string, hasHistory bool) error {
	if _, err := target.Exec(ctx, contentSourceSQL); err != nil {
		return err
	}
	if hasHistory {
		if _, err := target.Exec(ctx, `
 INSERT INTO import_uri_inputs
 SELECT t.family,h.scope_id,h.id,t.value,false,'[]',to_timestamp(h.ts/1000.0)
 FROM import_history h
 CROSS JOIN LATERAL (SELECT CASE WHEN h.kind='replace' THEN h.content->'m.new_content' ELSE h.content END value) b
 CROSS JOIN LATERAL (VALUES ('matrix_body',b.value->>'body'),('matrix_html',b.value->>'formatted_body')) t(family,value)
 WHERE h.kind IN ('text','replace','media') AND NOT h.redacted AND h.rejected IS NULL AND t.value IS NOT NULL
 AND (h.kind<>'media' OR t.family='matrix_body')`); err != nil {
			return err
		}
	}
	inputs, err := readURIInputs(ctx, target, "")
	if err != nil {
		return err
	}
	var uses [][]any
	for _, in := range inputs {
		if _, err := mapURIInput(in, origins, func(id uuid.UUID) uuid.UUID {
			uses = append(uses, []any{in.family, in.owner, in.id, id})
			return id
		}); err != nil {
			return err
		}
	}
	if _, err := target.CopyFrom(ctx, pgx.Identifier{"import_uri_carriers"}, []string{"family", "owner", "id", "source_id"}, pgx.CopyFromRows(uses)); err != nil {
		return err
	}
	_, err = target.Exec(ctx, `
 INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT DISTINCT c.source_id,c.owner,entity_bucket(c.owner),i.used_at,c.family
 FROM import_uri_carriers c JOIN import_uri_inputs i USING(family,owner,id)
 WHERE c.family NOT IN ('matrix_body','matrix_html')`)
	return err
}

func prepareContentRewrites(ctx context.Context, target pgx.Tx, origins []string) error {
	if _, err := target.Exec(ctx, `
 CREATE TEMP TABLE import_uri_matches ON COMMIT DROP AS
 SELECT c.*,f.id file_id,CASE WHEN f.id IS NOT NULL THEN NULL
  WHEN entity_bucket(c.owner) IS NULL THEN 'owner_bucket_unavailable'
  WHEN n.source_id IS NULL THEN 'source_record_unavailable' ELSE 'owner_file_unavailable' END refusal
 FROM import_uri_carriers c
 LEFT JOIN import_legacy_files n ON n.source_id=c.source_id
 LEFT JOIN import_file_destinations d ON (d.source_id,d.owner_id)=(c.source_id,c.owner)
 LEFT JOIN file f ON f.id=d.file_id;
 CREATE INDEX ON import_uri_matches(family,owner,id)`); err != nil {
		return err
	}
	rows, err := target.Query(ctx, `SELECT DISTINCT owner,source_id,file_id FROM import_uri_matches WHERE file_id IS NOT NULL`)
	if err != nil {
		return err
	}
	destinations := map[[2]uuid.UUID]uuid.UUID{}
	owned := map[[2]uuid.UUID]bool{}
	var owner, source, destination uuid.UUID
	if _, err := pgx.ForEachRow(rows, []any{&owner, &source, &destination}, func() error {
		destinations[[2]uuid.UUID{owner, source}] = destination
		owned[[2]uuid.UUID{owner, destination}] = true
		return nil
	}); err != nil {
		return err
	}
	inputs, err := readURIInputs(ctx, target, `i WHERE EXISTS(SELECT FROM import_uri_matches m WHERE (m.family,m.owner,m.id)=(i.family,i.owner,i.id))`)
	if err != nil {
		return err
	}
	verified := map[[2]uuid.UUID]bool{}
	var patches [][]any
	for _, in := range inputs {
		original := in.value
		in.value, err = mapURIInput(in, origins, func(id uuid.UUID) uuid.UUID { return destinations[[2]uuid.UUID{in.owner, id}] })
		if err != nil {
			return err
		}
		bad := false
		if _, err := mapURIInput(in, origins, func(id uuid.UUID) uuid.UUID {
			pair := [2]uuid.UUID{in.owner, id}
			bad = bad || !owned[pair]
			verified[pair] = true
			return id
		}); err != nil {
			return err
		}
		if bad {
			return fmt.Errorf("a rewritten %s still names a file without an owner placement", in.family)
		}
		if in.value != original {
			patches = append(patches, []any{in.family, in.owner, in.id, in.value})
		}
	}
	if _, err := target.CopyFrom(ctx, pgx.Identifier{"import_uri_values"}, []string{"family", "owner", "id", "value"}, pgx.CopyFromRows(patches)); err != nil {
		return err
	}
	var owners, files []uuid.UUID
	for pair := range verified {
		owners, files = append(owners, pair[0]), append(files, pair[1])
	}
	_, err = target.Exec(ctx, `
 INSERT INTO import_decoded_file_uses(owner_id,file_id)
 SELECT * FROM unnest($1::uuid[],$2::uuid[]) ON CONFLICT DO NOTHING`, owners, files)
	return err
}
