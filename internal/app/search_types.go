package app

import "slices"

// The wire selectors narrow the category's declared tuple rather than admitting extra kinds.
var searchTypes = map[string]SearchTuple{
	"SPACE":              {EntityType: "space"},
	"SUBSPACE":           {EntityType: "space"},
	"CALLOUT":            {EntityType: "post", Position: "callout"},
	"POST":               {EntityType: "post", Position: "response"},
	"WHITEBOARD":         {EntityType: "document", Kinds: []string{"excalidraw"}},
	"MEMO":               {EntityType: "document", Kinds: []string{"richtext"}},
	"COLLABORA_DOCUMENT": {EntityType: "document"},
	"USER":               {EntityType: "user"},
	"ORGANIZATION":       {EntityType: "organization"},
}

func (c SearchCategory) selectTypes(types []string) []SearchTuple {
	var selected []SearchTuple
	applies := false
	for _, tuple := range c.Tuples {
		for _, typ := range types {
			selector := searchTypes[typ]
			if selector.EntityType != tuple.EntityType || selector.Position != "" && selector.Position != tuple.Position {
				continue
			}
			applies = true
			narrowed := tuple
			switch {
			case typ == "COLLABORA_DOCUMENT":
				narrowed.Kinds = slices.DeleteFunc(slices.Clone(tuple.Kinds), func(kind string) bool { return kind == "richtext" || kind == "excalidraw" })
				if len(narrowed.Kinds) == 0 {
					continue
				}
			case len(selector.Kinds) != 0:
				narrowed.Kinds = selector.Kinds
				if len(tuple.Kinds) != 0 {
					narrowed.Kinds = slices.DeleteFunc(slices.Clone(tuple.Kinds), func(kind string) bool {
						return !slices.Contains(selector.Kinds, kind)
					})
					if len(narrowed.Kinds) == 0 {
						continue
					}
				}
			}
			selected = append(selected, narrowed)
		}
	}
	if !applies {
		return c.Tuples
	}
	return selected
}
