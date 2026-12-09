package postgres

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// ReadMeta's reflection lives here, at the database edge; the application receives the typed app.Meta.

type metaLeaf struct {
	path []string
	tier string
	typ  reflect.Type
}

// metaCatalog is ReadMeta's typed definition: per entity type its declared leaves; per (type, held tiers) the struct of the union of the held tiers'
// leaves, nested by path, every field a pointer, built the first time the combination appears and only read after.
// Scanning a row's raw meta into a fresh copy of it is the filter: an undeclared or unheld key has no field.
type metaAttribute struct {
	key, namespace, name, mode, kind string
	id                               uuid.UUID
}

type metaCatalog struct {
	attributes   map[string]metaAttribute
	choiceTypes  []byte
	profileSlots []metaProfileSlot
	leaves       map[string][]metaLeaf
	tiers        map[string][]string
	linkFacets   map[string]app.FacetFilters
	linkTiers    map[string]string
	linkPolicy   []byte   // configured typed links field tiers, bound with the facet demands
	demand       []byte   // the same configured tiers, bound once per read for the verdict
	composed     sync.Map // entity type and held tiers -> struct
}

// newMetaCatalog fails on a definition the composed struct cannot hold: a path declared twice (at two tiers), a path that
// is a prefix of another, or an extension path the statement does not fold (two or three levels).
// A definition is one declared meta leaf of an entity type (LoadMetaDefinitions): its hierarchical path (every dot a level: a
// profile field or location leaf, or an extension's namespace.name), its kind, its tier and, for a section, its value_schema.
func newMetaCatalog(definitions []sqlc.LoadMetaDefinitionsRow, profileSlots []metaProfileSlot) (*metaCatalog, error) {
	c := &metaCatalog{profileSlots: profileSlots, leaves: map[string][]metaLeaf{}, tiers: map[string][]string{},
		attributes: map[string]metaAttribute{}, linkFacets: map[string]app.FacetFilters{}, linkTiers: map[string]string{}}
	choiceTypes := map[string][]uuid.UUID{}
	demand := map[string]map[string][]string{}
	paths := map[string][]string{}
	for _, def := range definitions {
		if def.Kind == "typed_links" {
			c.linkTiers[def.EntityType] = def.Tier
			continue
		}
		path := strings.Split(def.Key, ".")
		if def.AttributeID != uuid.Nil {
			c.attributes[def.AttributeID.String()] = metaAttribute{key: def.Key, namespace: def.Namespace, name: def.Name, mode: def.Mode, kind: def.Kind, id: def.AttributeID}
		}
		if def.Kind == "link_role" {
			namespace, name, _ := strings.Cut(def.Key, ".")
			c.linkFacets[def.EntityType] = append(c.linkFacets[def.EntityType], app.FacetFilter{Namespace: &namespace, Names: []string{name}})
		}
		if def.Kind == "choice_set" {
			choiceTypes[def.EntityType] = append(choiceTypes[def.EntityType], def.AttributeID)
		}
		if def.Kind != "profile" && def.Kind != "file_id" && def.Kind != "image_ratio" && (len(path) < 2 || len(path) > 3) {
			return nil, fmt.Errorf("meta of %s: extension %s is not two or three levels", def.EntityType, def.Key)
		}
		c.leaves[def.EntityType] = append(c.leaves[def.EntityType], metaLeaf{path: path, tier: def.Tier, typ: leafType(def)})
		c.tiers[def.EntityType] = append(c.tiers[def.EntityType], def.Tier)
		addMetaDemand(demand, def)
		paths[def.EntityType] = append(paths[def.EntityType], def.Key)
	}
	if err := validateMetaPaths(paths); err != nil {
		return nil, err
	}
	for entityType, tiers := range c.tiers {
		slices.Sort(tiers)
		c.tiers[entityType] = slices.Compact(tiers)
	}
	var err error
	if c.demand, err = json.Marshal(demand); err != nil {
		return nil, err
	}
	if c.linkPolicy, err = json.Marshal(c.linkTiers); err != nil {
		return nil, err
	}
	c.choiceTypes, err = json.Marshal(choiceTypes)
	return c, err
}

func (c *metaCatalog) hasTypedLinks(header *app.NodeHeader, fields []string) bool {
	return c != nil && c.linkTiers[header.Type] != "" && slices.Contains(fields, "links") && header.CanReadField("links")
}

func addMetaDemand(demand map[string]map[string][]string, def sqlc.LoadMetaDefinitionsRow) {
	switch def.Key {
	case "display_name", "tagline":
		return
	}
	if def.Tier == "READ" || def.Tier == "READ_META" {
		return
	}
	part := "facets"
	if prefix, _, _ := strings.Cut(def.Key, "."); prefix == "description" || prefix == "location" {
		part = prefix
	}
	if demand[def.EntityType] == nil {
		demand[def.EntityType] = map[string][]string{}
	}
	tiers := demand[def.EntityType]
	if !slices.Contains(tiers[part], def.Tier) {
		tiers[part] = append(tiers[part], def.Tier)
	}
	if def.Kind == "link_role" && !slices.Contains(tiers["links"], def.Tier) {
		tiers["links"] = append(tiers["links"], def.Tier)
	}
}

func validateMetaPaths(paths map[string][]string) error {
	for entityType, keys := range paths {
		slices.Sort(keys)
		for i := 1; i < len(keys); i++ {
			if keys[i] == keys[i-1] {
				return fmt.Errorf("meta of %s: %s is declared at two tiers", entityType, keys[i])
			}
			if strings.HasPrefix(keys[i], keys[i-1]+".") {
				return fmt.Errorf("meta of %s: %s is a prefix of %s", entityType, keys[i-1], keys[i])
			}
		}
	}
	return nil
}

type metaProfileSlot struct {
	name, ratioPath string
	file, alt       int
	fixedRatio      any // Box the declared float64 once for the reflect-backed formatter.
	variableRatio   bool
}

// The generated profile is the storage schema for ReadMeta's image slots.
func metaProfileSlots(visuals []app.VisualConstraint) ([]metaProfileSlot, []string) {
	profile := reflect.TypeFor[sqlc.Profile]()
	boundary := regexp.MustCompile(`([a-z0-9])([A-Z])`)
	var slots []metaProfileSlot
	var names []string
	for i := range profile.NumField() {
		if slot, ok := strings.CutSuffix(profile.Field(i).Name, "FileID"); ok {
			alt, _ := profile.FieldByName(slot + "Alt")
			name := strings.ToLower(boundary.ReplaceAllString(slot, "${1}_${2}"))
			projection := metaProfileSlot{name: name, ratioPath: name + "_aspect_ratio", file: i, alt: alt.Index[0]}
			if index := slices.IndexFunc(visuals, func(c app.VisualConstraint) bool { return c.Name == name }); index >= 0 {
				limits := visuals[index]
				projection.variableRatio = limits.MinAspectRatio < limits.MaxAspectRatio
				if limits.MinAspectRatio == limits.MaxAspectRatio && limits.MinAspectRatio > 0 {
					projection.fixedRatio = limits.MinAspectRatio
				}
			}
			slots = append(slots, projection)
			names = append(names, name)
		}
	}
	return slots, names
}

// metaSelection translates the public paths to the stored keys before the statement reads any carrier.
type metaSelection struct {
	banner                   bool
	sections, choices, links []uuid.UUID
}

func (c *metaCatalog) selectFacets(fields []string, filters app.FacetFilters) metaSelection {
	var selected metaSelection
	if !slices.Contains(fields, "facets") {
		return selected
	}
	selected.banner = slices.ContainsFunc(c.profileSlots, func(slot metaProfileSlot) bool {
		return slot.variableRatio && filters.Matches("profile", slot.name)
	})
	for _, attribute := range c.attributes {
		namespace, name, _ := strings.Cut(attribute.key, ".")
		if !filters.Matches(namespace, name) {
			continue
		}
		switch attribute.kind {
		case "section":
			selected.sections = append(selected.sections, attribute.id)
		case "choice_set":
			selected.choices = append(selected.choices, attribute.id)
		case "link_role":
			selected.links = append(selected.links, attribute.id)
		}
	}
	return selected
}

type metaValue struct {
	carrier, key      string
	item              *uuid.UUID
	order             *int32
	raw               json.RawMessage
	text, detail, uri *string
	file              *app.ActorLinkFile
	flags             []bool
}

func compareMetaValue(a, b metaValue) int {
	if order := cmp.Or(cmp.Compare(a.carrier, b.carrier), cmp.Compare(a.key, b.key)); order != 0 {
		return order
	}
	if a.order != nil && b.order != nil && *a.order != *b.order {
		return cmp.Compare(*a.order, *b.order)
	}
	if a.item != nil && b.item != nil {
		return bytes.Compare(a.item[:], b.item[:])
	}
	return 0
}

type metaCarriers struct {
	choices  map[string][]app.MetaChoice
	selected map[string][]*uuid.UUID
	sets     map[string][]app.MetaChoiceSet
	links    map[string][]app.ActorLink
}

// scan maps raw carrier rows to a fresh instance of the cached type for the held tiers.
func (c *metaCatalog) scan(header *app.NodeHeader, profile sqlc.Profile, banner json.RawMessage, rows []metaValue, fields []string, filters app.FacetFilters, links bool) (*app.Meta, error) {
	meta := &app.Meta{DisplayName: header.DisplayName, Tagline: header.Tagline, Facets: []app.MetaFacet{}}
	facets := slices.Contains(fields, "facets")
	if links {
		meta.Links = []app.ActorLink{}
	}
	if !facets && len(rows) == 0 && !slices.Contains(fields, "description") && !slices.Contains(fields, "location") {
		return meta, nil
	}
	if len(rows) > 1 {
		slices.SortFunc(rows, compareMetaValue)
	}
	level := reflect.New(c.composedType(header.Type, header.Has)).Elem()
	if err := c.scanProfile(level, profile, banner, fields, filters, facets); err != nil {
		return nil, fmt.Errorf("meta of %s (profile): %w", header.Type, err)
	}
	carriers := metaCarriers{choices: map[string][]app.MetaChoice{}, selected: map[string][]*uuid.UUID{},
		sets: map[string][]app.MetaChoiceSet{}, links: map[string][]app.ActorLink{}}
	for _, row := range rows {
		if !facets && (!links || row.carrier != "link_role") {
			continue
		}
		if err := c.assignValue(level, row, &carriers); err != nil {
			return nil, fmt.Errorf("meta of %s (%s): %w", header.Type, row.carrier, err)
		}
	}
	carriers.apply(level)
	if links {
		meta.Links = carriers.orderedLinks()
	}
	meta.Description, _ = metaField(level, "description").(*string)
	meta.Location = metaField(level, "location")
	if facets {
		meta.Facets = metaFacets(level, filters)
	}
	return meta, nil
}

func (c *metaCatalog) scanProfile(level reflect.Value, profile sqlc.Profile, banner json.RawMessage, fields []string, filters app.FacetFilters, facets bool) error {
	if profile.Description != nil && slices.Contains(fields, "description") {
		setMeta(level, "description", *profile.Description)
	}
	if slices.Contains(fields, "location") {
		if err := decodeMeta(level, "location", profile.Location); err != nil {
			return err
		}
	}
	if !facets {
		return nil
	}
	stored := reflect.ValueOf(profile)
	ratioFile := cmp.Or(profile.BannerFileID, &uuid.Nil)
	for _, slot := range c.profileSlots {
		if !filters.Matches("profile", slot.name) {
			continue
		}
		file, _ := stored.Field(slot.file).Interface().(*uuid.UUID)
		if file == nil || !maySetMeta(level, slot.name+"_file_id") {
			continue
		}
		setMeta(level, slot.name+"_file_id", *file)
		if alt, _ := stored.Field(slot.alt).Interface().(*string); alt != nil {
			setMeta(level, slot.name+"_alt", *alt)
		}
		if slot.fixedRatio != nil {
			setMeta(level, slot.ratioPath, slot.fixedRatio)
		} else if slot.variableRatio && *file == *ratioFile {
			if err := imageRatio(level, slot.name, banner); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *metaCarriers) orderedLinks() []app.ActorLink {
	links := make([]app.ActorLink, 0)
	for _, group := range m.links {
		links = append(links, group...)
	}
	slices.SortFunc(links, func(a, b app.ActorLink) int {
		return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), bytes.Compare(a.ID[:], b.ID[:]))
	})
	return links
}

func (m *metaCarriers) apply(level reflect.Value) {
	for key, rows := range m.sets {
		for i := range rows {
			id := rows[i].ChoiceSet.ID.String()
			rows[i].ChoiceSet.Values, rows[i].Selected = m.choices[id], m.selected[id]
		}
		slices.SortStableFunc(rows, func(a, b app.MetaChoiceSet) int { return cmp.Compare(a.Order, b.Order) })
		setMeta(level, key, rows)
	}
	for key, rows := range m.links {
		setMeta(level, key, rows)
	}
}

func (c *metaCatalog) assignValue(level reflect.Value, row metaValue, values *metaCarriers) error {
	switch row.carrier {
	case "choice":
		value := app.MetaChoice{ID: row.item, Value: row.text, Description: row.detail,
			SortOrder: metaOrder(row.order), Settings: row.raw}
		values.choices[row.key] = append(values.choices[row.key], value)
	case "label":
		values.selected[row.key] = append(values.selected[row.key], row.item)
	default:
		if attribute, ok := c.attributes[row.key]; ok && maySetMeta(level, attribute.key) {
			return assignAttribute(level, row, attribute, values)
		}
	}
	return nil
}

func assignAttribute(level reflect.Value, row metaValue, attribute metaAttribute, values *metaCarriers) error {
	switch row.carrier {
	case "section":
		return decodeMeta(level, attribute.key, row.raw)
	case "choice_set":
		var config struct {
			Order        *int `json:"order"`
			DisplayLabel any  `json:"display_label"`
		}
		if err := json.Unmarshal(row.raw, &config); err != nil {
			return err
		}
		order := int(^uint(0) >> 1)
		if config.Order != nil {
			order = *config.Order
		}
		value := &app.MetaChoiceSetRef{ID: row.item, Namespace: &attribute.namespace, Name: &attribute.name,
			Settings: row.raw}
		value.DisplayLabel, _ = config.DisplayLabel.(string)
		if row.text != nil {
			value.InstanceName = *row.text
		}
		if attribute.mode != "" {
			value.Mode = &attribute.mode
		}
		values.sets[attribute.key] = append(values.sets[attribute.key], app.MetaChoiceSet{ChoiceSet: value, Order: order})
	case "link_role":
		value := app.ActorLink{ID: *row.item, Role: attribute.name, URI: *row.uri, Title: row.text,
			Description: row.detail, SortOrder: int(*row.order), File: row.file}
		values.links[attribute.key] = append(values.links[attribute.key], value)
	}
	return nil
}

func metaOrder(order *int32) *int {
	if order == nil {
		return nil
	}
	n := int(*order)
	return &n
}

func imageRatio(level reflect.Value, slot string, raw json.RawMessage) error {
	name := slot + "_aspect_ratio"
	if len(raw) == 0 || !maySetMeta(level, name) {
		return nil
	}
	var image struct {
		Ratio  *float64 `json:"imageAspectRatio"`
		Width  *float64 `json:"imageWidth"`
		Height *float64 `json:"imageHeight"`
	}
	if err := json.Unmarshal(raw, &image); err != nil {
		return err
	}
	if image.Ratio != nil {
		setMeta(level, name, *image.Ratio)
	} else if image.Width != nil && image.Height != nil && *image.Height != 0 {
		setMeta(level, name, *image.Width / *image.Height)
	}
	return nil
}

func maySetMeta(level reflect.Value, path string) bool {
	_, ok := metaPath(level, path, false)
	return ok
}

func decodeMeta(level reflect.Value, path string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	field, ok := metaPath(level, path, true)
	if !ok {
		return nil
	}
	return json.Unmarshal(raw, field.Addr().Interface())
}

func setMeta(level reflect.Value, path string, value any) {
	field, ok := metaPath(level, path, true)
	if !ok {
		return
	}
	field.Set(reflect.New(field.Type().Elem()))
	field.Elem().Set(reflect.ValueOf(value))
}

func metaPath(level reflect.Value, path string, allocate bool) (reflect.Value, bool) {
	for {
		key, rest, nested := strings.Cut(path, ".")
		next, ok := metaChild(level, key)
		if !nested {
			return next, ok
		}
		if !ok || next.Kind() != reflect.Pointer || next.Type().Elem().Kind() != reflect.Struct {
			return reflect.Value{}, false
		}
		if next.IsNil() {
			empty := reflect.New(next.Type().Elem())
			if allocate {
				next.Set(empty)
			}
			next = empty
		}
		level = next.Elem()
		path = rest
	}
}

func (c *metaCatalog) composedType(entityType string, held func(string) bool) reflect.Type {
	var tiers []string
	for _, tier := range c.tiers[entityType] {
		if held(tier) {
			tiers = append(tiers, tier)
		}
	}
	key := entityType + "|" + strings.Join(tiers, ",")
	if t, ok := c.composed.Load(key); ok {
		return t.(func() reflect.Type)()
	}
	build := sync.OnceValue(func() reflect.Type {
		root := &metaNode{}
		for _, leaf := range c.leaves[entityType] {
			if slices.Contains(tiers, leaf.tier) {
				root.add(leaf.path, leaf.typ)
			}
		}
		return root.build()
	})
	t, _ := c.composed.LoadOrStore(key, build)
	return t.(func() reflect.Type)()
}

type metaNode struct {
	leaf     reflect.Type
	keys     []string
	children map[string]*metaNode
}

func (n *metaNode) add(path []string, leaf reflect.Type) {
	if len(path) == 0 {
		n.leaf = leaf
		return
	}
	if n.children == nil {
		n.children = map[string]*metaNode{}
	}
	child := n.children[path[0]]
	if child == nil {
		child = &metaNode{}
		n.children[path[0]], n.keys = child, append(n.keys, path[0])
	}
	child.add(path[1:], leaf)
}

// build is the node's struct: a leaf field carries the meta:"leaf" tag, a level a nested struct; every field a pointer.
func (n *metaNode) build() reflect.Type {
	slices.Sort(n.keys)
	fields := make([]reflect.StructField, 0, len(n.keys))
	for i, key := range n.keys {
		child, tag := n.children[key], `json:"`+key+`"`
		t := child.leaf
		if t == nil {
			t = child.build()
		} else {
			tag += ` meta:"leaf"`
		}
		fields = append(fields, reflect.StructField{Name: fmt.Sprintf("F%d", i), Type: nullable(t), Tag: reflect.StructTag(tag)})
	}
	return reflect.StructOf(fields)
}

// metaField is a profile field of a scanned meta by its name (description, location), nil when absent.
func metaField(level reflect.Value, name string) any {
	if field, ok := metaChild(level, name); ok && !field.IsNil() {
		return field.Interface()
	}
	return nil
}

// metaFacets are a scanned meta's extensions as About.facets entries: namespace = the path's first level, name = the rest,
// value = the leaf; ordered by path. The profile fields are not facets.
func metaFacets(level reflect.Value, filters app.FacetFilters) []app.MetaFacet {
	facets := []app.MetaFacet{}
	t := level.Type()
	for i, field := range metaShapeOf(t).fields {
		namespace := field.name
		if slot, image := strings.CutSuffix(namespace, "_file_id"); image {
			if filters.Matches("profile", slot) {
				facets = append(facets, app.MetaFacet{Namespace: "profile", Name: slot, Value: metaImage(level, slot)})
			}
			continue
		}
		if namespace == "location" || field.leaf {
			continue
		}
		if len(filters) > 0 && !slices.ContainsFunc(filters, func(f app.FacetFilter) bool {
			return f.Namespace == nil || *f.Namespace == namespace
		}) {
			continue
		}
		if entry := level.Field(i); !entry.IsNil() {
			collectFacets(entry.Elem(), namespace, "", filters, &facets)
		} else {
			collectFacets(reflect.New(t.Field(i).Type.Elem()).Elem(), namespace, "", filters, &facets)
		}
	}
	return facets
}

// A nil outer pointer omits a masked field. A nil inner pointer encodes a permitted but absent value.
type metaImageValue struct {
	Alt         **string  `json:"alt,omitempty"`
	AspectRatio **float64 `json:"aspect_ratio,omitempty"`
	FileID      uuid.UUID `json:"file_id"`
}

func metaImage(level reflect.Value, slot string) any {
	id, _ := metaChild(level, slot+"_file_id")
	if id.IsNil() {
		return nil
	}
	value := metaImageValue{FileID: id.Elem().Interface().(uuid.UUID)}
	if field, ok := metaChild(level, slot+"_alt"); ok {
		value.Alt = field.Addr().Interface().(**string)
	}
	if field, ok := metaChild(level, slot+"_aspect_ratio"); ok {
		value.AspectRatio = field.Addr().Interface().(**float64)
	}
	return value
}

func collectFacets(level reflect.Value, namespace, prefix string, filters app.FacetFilters, facets *[]app.MetaFacet) {
	t := level.Type()
	for i, child := range metaShapeOf(t).fields {
		name, field := prefix+child.name, level.Field(i)
		if child.leaf {
			if !filters.Matches(namespace, name) {
				continue
			}
			var value any
			if !field.IsNil() {
				value = field.Interface()
			}
			*facets = append(*facets, app.MetaFacet{Namespace: namespace, Name: name, Value: value})
			continue
		}
		next := reflect.New(t.Field(i).Type.Elem()).Elem() // an absent level: its leaves are configured, so null
		if !field.IsNil() {
			next = field.Elem()
		}
		collectFacets(next, namespace, name+".", filters, facets)
	}
}

type metaShapeField struct {
	name string
	leaf bool
}

type metaShape struct {
	fields []metaShapeField
	byName map[string]int
}

// StructOf interns composed types. The field index describes a type, never a row's values or grants.
var metaShapes sync.Map // reflect.Type -> *metaShape

func metaShapeOf(t reflect.Type) *metaShape {
	if cached, ok := metaShapes.Load(t); ok {
		return cached.(*metaShape)
	}
	shape := &metaShape{fields: make([]metaShapeField, t.NumField()), byName: make(map[string]int, t.NumField())}
	for i := range shape.fields {
		tag := t.Field(i).Tag
		name := tag.Get("json")
		shape.fields[i] = metaShapeField{name: name, leaf: tag.Get("meta") == "leaf"}
		shape.byName[name] = i
	}
	cached, _ := metaShapes.LoadOrStore(t, shape)
	return cached.(*metaShape)
}

func metaChild(level reflect.Value, name string) (reflect.Value, bool) {
	if i, ok := metaShapeOf(level.Type()).byName[name]; ok {
		return level.Field(i), true
	}
	return reflect.Value{}, false
}

// leafType is a declared leaf's Go type: a stored image's file id, a profile text, a carrier's typed value, or a location
// leaf's stored value.
func leafType(def sqlc.LoadMetaDefinitionsRow) reflect.Type {
	switch {
	case def.Kind == "image_ratio":
		return reflect.TypeFor[float64]()
	case def.Kind == "file_id":
		return reflect.TypeFor[uuid.UUID]()
	case def.Kind == "profile" && !strings.HasPrefix(def.Key, "location."):
		return reflect.TypeFor[string]()
	case def.Kind != "profile":
		return carrierType(def)
	}
	return reflect.TypeFor[any]()
}

// nullable makes a value type nil-able, so an absent or NULL stored value decodes to nil (null).
func nullable(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface {
		return t
	}
	return reflect.PointerTo(t)
}

func carrierType(def sqlc.LoadMetaDefinitionsRow) reflect.Type {
	switch def.Kind {
	case "choice_set":
		return reflect.TypeFor[[]app.MetaChoiceSet]()
	case "link_role":
		return reflect.TypeFor[[]app.ActorLink]()
	}
	var schema map[string]any
	if json.Unmarshal(def.ValueSchema, &schema) != nil {
		return reflect.TypeFor[any]() // a section without a declared value_schema keeps its stored value
	}
	return schemaType(schema)
}

// schemaType is the Go type of a declared JSON schema; a construct it does not type keeps the stored value as is.
func schemaType(schema map[string]any) reflect.Type {
	kind, _ := schema["type"].(string)
	if kinds, ok := schema["type"].([]any); ok {
		for _, k := range kinds {
			if k != "null" {
				kind, _ = k.(string)
			}
		}
	}
	switch kind {
	case "string":
		return reflect.TypeFor[string]()
	case "boolean":
		return reflect.TypeFor[bool]()
	case "integer":
		return reflect.TypeFor[int64]()
	case "number":
		return reflect.TypeFor[float64]()
	case "array":
		items, _ := schema["items"].(map[string]any)
		return reflect.SliceOf(nullable(schemaType(items)))
	case "object":
		properties, _ := schema["properties"].(map[string]any)
		if len(properties) == 0 {
			break
		}
		node := &metaNode{}
		for name, property := range properties {
			p, _ := property.(map[string]any)
			node.add([]string{name}, schemaType(p))
		}
		return node.build()
	}
	return reflect.TypeFor[any]()
}
