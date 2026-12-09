package about

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/kind"
)

type choiceValue struct {
	Key   string  `json:"id"`
	Label *string `json:"label"`
}
type purpose struct {
	Owner     uuid.UUID
	Why, Who  *string
	UpdatedAt time.Time
}
type classification struct {
	ID, Owner                uuid.UUID
	Name, Label, Cardinality string
	Values                   []choiceValue
	Selected                 []string
	Visible                  bool
	Order                    int
}
type tagset struct {
	ID, Owner             uuid.UUID
	Name, Type, Attribute string
	Tags                  []string
	Values                []string
}

// tagsetAttributes: legacy reserved tagset name -> the declared choice-set attribute holding it (PRO03/PRO05).
var tagsetAttributes = map[string]string{"default": "tags", "skills": "skills", "keywords": "keywords", "capabilities": "capabilities"}

type reference struct {
	ID, Owner          uuid.UUID
	URI, Role          string
	Title, Description *string
	CreatedAt          time.Time
}
type Children struct {
	Profiles, ReferenceOutcomes                                                json.RawMessage
	Purposes                                                                   []purpose
	Groups                                                                     []classification
	Tagsets                                                                    []tagset
	Links                                                                      []reference
	DroppedTags, DuplicateTags, EmptyTags                                      []uuid.UUID
	TagValuesRead, TagValuesWritten, ClassValues, ClassSelections, TagsetsRead int
}

//go:embed source.sql
var childrenSourceSQL string

//go:embed children_write.sql
var ChildrenSQL string

func ReadChildren(ctx context.Context, source pgx.Tx, owners map[uuid.UUID]uuid.UUID, kinds map[uuid.UUID]string) (data Children, err error) {
	if err = source.QueryRow(ctx, childrenSourceSQL, owners, kinds).Scan(&data); err != nil {
		return data, err
	}
	data.TagsetsRead = len(data.Tagsets) + len(data.DroppedTags)
	if err = lowerClassifications(&data); err == nil {
		err = lowerTagsets(&data)
	}
	return data, err
}

func lowerClassifications(data *Children) error {
	for i := range data.Groups {
		g := &data.Groups[i]
		g.Name = kind.ChoiceKey(g.Label)
		if g.Name == "" || len(g.Values) == 0 {
			return fmt.Errorf("classification %s has an empty definition", g.ID)
		}
		switch g.Cardinality {
		case "single-select":
			if len(g.Selected) > 1 {
				return fmt.Errorf("classification %s exceeds single selection", g.ID)
			}
		case "multi-select":
		default:
			return fmt.Errorf("classification %s has unknown cardinality", g.ID)
		}
		ids := map[string]bool{}
		for _, v := range g.Values {
			if v.Key == "" || ids[v.Key] {
				return fmt.Errorf("classification %s repeats a source value", g.ID)
			}
			ids[v.Key] = true
		}
		for _, key := range g.Selected {
			if !ids[key] {
				return fmt.Errorf("classification %s has unresolved selection", g.ID)
			}
		}
		data.ClassValues += len(g.Values)
		data.ClassSelections += len(g.Selected)
	}
	return nil
}

func lowerTagsets(data *Children) error {
	for i := range data.Tagsets {
		t := &data.Tagsets[i]
		t.Values = []string{}
		t.Attribute = tagsetAttributes[strings.ToLower(t.Name)]
		if t.Attribute == "" || t.Type != "freeform" {
			return fmt.Errorf("tagset %s has no profile vocabulary correspondence", t.ID)
		}
		seen := map[string]bool{}
		for _, label := range t.Tags {
			key := kind.ChoiceKey(label)
			if key == "" { // an empty comma-delimited entry is dropped and counted
				data.EmptyTags = append(data.EmptyTags, t.ID)
				continue
			}
			if seen[key] {
				data.DuplicateTags = append(data.DuplicateTags, t.ID)
				continue
			}
			seen[key] = true
			t.Values = append(t.Values, label)
		}
		data.TagValuesRead += len(t.Tags)
		data.TagValuesWritten += len(t.Values)
	}
	data.Tagsets = slices.DeleteFunc(data.Tagsets, func(t tagset) bool { return len(t.Values) == 0 })
	return nil
}
