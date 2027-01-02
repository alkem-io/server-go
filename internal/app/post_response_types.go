package app

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

var (
	errPostNoResponses        = &ValidationError{Message: "AKP01: parent post accepts no ordinary responses", Cause: domain.ErrInvalid}
	errPostResponseKind       = &ValidationError{Message: "AKP02: response kind does not match the parent policy", Cause: domain.ErrInvalid}
	errPostDocumentType       = &ValidationError{Message: "AKP03: document type does not match the response policy", Cause: domain.ErrInvalid}
	errPostImmutableResponses = &ValidationError{Message: "AKP04: live response types are immutable", Cause: domain.ErrInvalid}
)

var postResponseFamilies = map[string]string{
	"post": "text", "link": "link", "task": "task",
	"whiteboard": "document", "memo": "document", "collabora_document": "document",
}

// PostResponseFamily projects an ordinary contribution type onto the legacy post kind.
func PostResponseFamily(responseType string) string {
	return postResponseFamilies[responseType]
}

func PostResponseTypesForFamilies(families []string) []string {
	var types []string
	for responseType, family := range postResponseFamilies {
		if slices.Contains(families, family) {
			types = append(types, responseType)
		}
	}
	slices.Sort(types)
	return types
}

// PostResponseKind preserves the legacy responseKind wire field where one family is representable.
func PostResponseKind(postKind string, allowed []string) string {
	if postKind == "form" {
		return "form_response"
	}
	if len(allowed) == 0 {
		return ""
	}
	family := PostResponseFamily(allowed[0])
	for _, t := range allowed[1:] {
		if PostResponseFamily(t) != family {
			return ""
		}
	}
	return family
}

var officeResponseTypes = []string{"office_text", "office_sheet", "office_slides", "office_drawing", "pdf"}

// postDocumentResponseType translates a document subtype to its ordinary response token.
func postDocumentResponseType(docType string) string {
	switch docType {
	case "excalidraw":
		return "whiteboard"
	case "richtext":
		return "memo"
	default:
		if slices.Contains(officeResponseTypes, docType) {
			return "collabora_document"
		}
		return ""
	}
}

func decodeResponseTypeSelection(value any) ([]string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, errPostResponseKind
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var selected []string
	if json.Unmarshal(raw, &selected) != nil || selected == nil {
		return nil, errPostResponseKind
	}
	return selected, nil
}

type postResponseDefinition struct {
	base, ordinary     map[string]any
	documents, allowed []string
}

func decodePostResponseDefinition(framing string, raw json.RawMessage) (postResponseDefinition, error) {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	base, ok := value.(map[string]any)
	if err != nil || !ok && value != nil {
		return postResponseDefinition{}, errPostDocumentType
	}
	return postResponseDefinitionFromMap(framing, base)
}

func postResponseDefinitionFromMap(framing string, base map[string]any) (postResponseDefinition, error) {
	ordinary, err := postOrdinaryPolicy(framing, base)
	if err != nil {
		return postResponseDefinition{}, err
	}
	documents, err := documentTypesFromPolicy(ordinary)
	return postResponseDefinition{base: base, ordinary: ordinary, documents: documents}, err
}

func (d *postResponseDefinition) normalize(schemas *kind.Schemas, postKind, framing string, allowed []string, legacy *string) error {
	var err error
	d.allowed, err = normalizePostResponseTypes(postKind, allowed, legacy, d.documents)
	if err != nil {
		return err
	}
	if err := d.validatePolicy(schemas, framing); err != nil {
		return invalidCarrier("response policy", err)
	}
	return nil
}

func normalizePostResponseTypes(postKind string, allowed []string, legacy *string, documents []string) ([]string, error) {
	documentChoices := make([]string, len(documents))
	for i, doc := range documents {
		documentChoices[i] = postDocumentResponseType(doc)
	}
	allowed, err := compatibleResponseTypes(postKind, allowed, legacy, documentChoices)
	if err != nil {
		return nil, err
	}
	if postKind == "task_board" && !slices.ContainsFunc([]string{"post", "task"}, func(t string) bool { return slices.Equal(allowed, []string{t}) }) {
		return nil, errPostResponseKind
	}
	for _, t := range allowed {
		family := PostResponseFamily(t)
		if family == "" || family == "task" && postKind != "task_board" {
			return nil, errPostResponseKind
		}
	}
	if slices.ContainsFunc(documentChoices, func(t string) bool { return !slices.Contains(allowed, t) }) {
		return nil, errPostDocumentType
	}
	return allowed, nil
}

func responseDocumentTypes(framing string, policy json.RawMessage) ([]string, error) {
	_, fields, err := decodePostResponsePolicy(framing, policy)
	if err != nil {
		return nil, errPostDocumentType
	}
	return documentTypesFromPolicy(fields)
}

func documentTypesFromPolicy(fields map[string]any) ([]string, error) {
	value, present := fields["allowed_document_types"]
	if !present {
		return nil, nil
	}
	values, ok := value.([]any)
	if !ok || len(values) == 0 {
		return nil, errPostDocumentType
	}
	types := make([]string, 0, len(values))
	for _, value := range values {
		doc, ok := value.(string)
		if !ok || postDocumentResponseType(doc) == "" || slices.Contains(types, doc) {
			return nil, errPostDocumentType
		}
		types = append(types, doc)
	}
	return types, nil
}

func compatibleResponseTypes(postKind string, allowed []string, legacy *string, documents []string) ([]string, error) {
	if allowed == nil {
		switch {
		case legacy == nil && postKind == "task_board":
			allowed = []string{"task"}
		case legacy == nil || *legacy == "form_response":
			allowed = []string{}
		case *legacy == "text":
			allowed = []string{"post"}
		case *legacy == "task" || *legacy == "link":
			allowed = []string{*legacy}
		case *legacy == "document":
			if len(documents) == 0 {
				return nil, errPostDocumentType
			}
			allowed = documents
		default:
			return nil, errPostResponseKind
		}
	}
	if legacy != nil && *legacy != PostResponseKind(postKind, allowed) {
		return nil, errPostResponseKind
	}
	return allowed, nil
}

func (p *PostCreationParent) responsePolicy(submission bool) json.RawMessage {
	if submission {
		return p.ResponsePolicy
	}
	return PostOrdinarySettings(cmp.Or(p.BoardFraming, p.Kind), p.ResponsePolicy)
}

// PostOrdinarySettings selects the separate ordinary carrier on a form.
func PostOrdinarySettings(framing string, raw json.RawMessage) json.RawMessage {
	if framing != "form" {
		return raw
	}
	var fields struct{ Ordinary json.RawMessage }
	if len(raw) != 0 && json.Unmarshal(raw, &fields) != nil {
		return raw
	}
	if len(fields.Ordinary) == 0 {
		return json.RawMessage("{}")
	}
	return fields.Ordinary
}

func (d *postResponseDefinition) validatePolicy(schemas *kind.Schemas, framing string) error {
	if _, present := d.base["allowed_document_types"]; framing == "form" && present {
		return errPostDocumentType
	}
	ordinary, present := d.base["ordinary"]
	if present && framing != "form" {
		return domain.ErrInvalid
	}
	delete(d.base, "ordinary")
	var value any
	if d.base != nil {
		value = d.base
	}
	if err := schemas.NormalizeValue("entity_type", "post.response_policy", value); err != nil || !present {
		return err
	}
	if err := schemas.NormalizeValue("entity_type", "post.response_policy", ordinary); err != nil {
		return err
	}
	if _, present := d.ordinary["read"]; present {
		return domain.ErrInvalid
	}
	d.base["ordinary"] = ordinary
	return nil
}

func (d *postResponseDefinition) store(framing string, requireAudience, openCopiedForm bool) (json.RawMessage, *string, error) {
	d.narrow(d.allowed)
	audience, err := splitResponseAudience(framing, d.base, requireAudience, openCopiedForm)
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(d.base)
	return raw, audience, err
}

func AdmitPostResponseDocument(allowed []string, policy json.RawMessage, docType string) error {
	responseType := postDocumentResponseType(docType)
	if responseType == "" || !slices.Contains(allowed, responseType) {
		return errPostDocumentType
	}
	if responseType == "collabora_document" {
		restriction, err := responseDocumentTypes("", policy)
		if err != nil || len(restriction) > 0 && !slices.Contains(restriction, docType) {
			return errPostDocumentType
		}
	}
	return nil
}

func (d *postResponseDefinition) narrow(allowed []string) {
	if len(d.documents) == 0 {
		return
	}
	office := slices.DeleteFunc(d.documents, func(doc string) bool { return !slices.Contains(officeResponseTypes, doc) })
	// Omit the canonical full group. A restriction or a different full order changes the legacy projection.
	if len(office) == 0 || slices.Equal(office, officeResponseTypes) || !slices.Contains(allowed, "collabora_document") {
		delete(d.ordinary, "allowed_document_types")
		d.documents = nil
	} else {
		d.ordinary["allowed_document_types"] = office
		d.documents = office
	}
}

func decodePostResponsePolicy(framing string, raw json.RawMessage) (policy, ordinary map[string]any, err error) {
	policy, err = mergePostSetting(raw, nil)
	if err != nil {
		return nil, nil, err
	}
	ordinary, err = postOrdinaryPolicy(framing, policy)
	return policy, ordinary, err
}

func postOrdinaryPolicy(framing string, policy map[string]any) (map[string]any, error) {
	if framing != "form" {
		return policy, nil
	}
	ordinary, ok := policy["ordinary"].(map[string]any)
	if !ok && policy["ordinary"] != nil {
		return nil, errPostDocumentType
	}
	return ordinary, nil
}

// postLegacyDocumentTypes projects the old subtype list from the ordinary list and its Office restriction.
func postLegacyDocumentTypes(allowed, office []string) []string {
	if len(office) == 0 {
		office = officeResponseTypes
	}
	var docs []string
	for i, token := range allowed {
		switch token {
		case "whiteboard":
			if !slices.Contains(docs, "excalidraw") {
				docs = append(docs, "excalidraw")
			}
		case "memo":
			if !slices.Contains(docs, "richtext") {
				docs = append(docs, "richtext")
			}
		case "collabora_document":
			n := len(office)
			if n > 1 && slices.Contains(allowed[i+1:], token) {
				n = 1
			}
			docs = append(docs, office[:n]...)
			office = office[n:]
		}
	}
	return docs
}

// ProjectPostResponsePolicy gives old readers and portable templates the same response policy.
func ProjectPostResponsePolicy(raw json.RawMessage, framing string, allowed []string, read string) (map[string]any, error) {
	policy, ordinary, err := decodePostResponsePolicy(framing, raw)
	if err != nil {
		return nil, err
	}
	office, err := documentTypesFromPolicy(ordinary)
	if err != nil {
		return nil, err
	}
	if docs := postLegacyDocumentTypes(allowed, office); len(docs) > 0 {
		if ordinary == nil {
			ordinary = make(map[string]any, 1)
			policy["ordinary"] = ordinary
		}
		ordinary["allowed_document_types"] = docs
	}
	if read != "" {
		policy["read"] = read
	}
	return policy, nil
}
