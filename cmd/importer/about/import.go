package about

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/cmd/importer/spine"
)

//go:embed profiles_write.sql
var profilesSQL string

type profile struct {
	Owner                uuid.UUID
	Title                string
	Tagline, Description *string
	Location             json.RawMessage
	UpdatedAt            time.Time
}

// Import is the one generic profile pass. It runs after every entity family and writes the About of every entity
// a family registered in import_profile_source: the profile, its tags, purpose, classifications and links.
func Import(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
	owners, kinds := map[uuid.UUID]uuid.UUID{}, map[uuid.UUID]string{}
	rows, err := target.Query(ctx, `SELECT o.entity_id,o.profile_id,e.entity_type::text FROM import_profile_source o JOIN entity e ON e.id=o.entity_id`)
	if err != nil {
		return err
	}
	var owner, id uuid.UUID
	var kind string
	if _, err = pgx.ForEachRow(rows, []any{&owner, &id, &kind}, func() error {
		owners[owner], kinds[owner] = id, kind
		return nil
	}); err != nil {
		return err
	}
	children, err := ReadChildren(ctx, source, owners, kinds)
	if err != nil {
		return err
	}
	var profiles []profile
	if err = json.Unmarshal(children.Profiles, &profiles); err != nil {
		return err
	}
	if len(profiles) != len(owners) {
		return fmt.Errorf("profile pass: %d registered entities, %d admitted source profiles", len(owners), len(profiles))
	}
	named, err := nameBlankProfiles(ctx, target, profiles)
	if err != nil {
		return err
	}
	report["PRO06/handle_as_display_name"] = actors.Count{Written: int64(len(named)), AlteredIDs: named}
	titles := report["title"]
	byOwner := make(map[uuid.UUID]string, len(profiles))
	for _, p := range profiles {
		byOwner[p.Owner] = p.Title
	}
	titles.AlteredIDs = append(titles.AlteredIDs, spine.ShortenTitles(byOwner)...)
	for i := range profiles {
		profiles[i].Title = byOwner[profiles[i].Owner]
	}
	report["title"] = titles
	payload, err := json.Marshal(map[string]any{"Profiles": profiles, "Children": children})
	if err != nil {
		return err
	}
	if _, err = target.Exec(ctx, profilesSQL+ChildrenSQL, pgx.QueryExecModeSimpleProtocol, string(payload)); err != nil {
		return err
	}
	distinct := map[uuid.UUID]bool{}
	for _, p := range owners {
		distinct[p] = true
	}
	report["profile"] = actors.Count{Read: int64(len(distinct)), Written: int64(len(profiles))}
	report["space_purpose"] = actors.Count{Read: int64(len(children.Purposes)), Written: int64(len(children.Purposes))}
	report["space_classification"] = actors.Count{Read: int64(len(children.Groups)), Written: int64(len(children.Groups))}
	report["space_classification_value"] = actors.Count{Read: int64(children.ClassValues), Written: int64(children.ClassValues)}
	report["space_classification_selection"] = actors.Count{Read: int64(children.ClassSelections), Written: int64(children.ClassSelections)}
	report["profile_tagset"] = actors.Count{Read: int64(children.TagsetsRead), Written: int64(len(children.Tagsets)), Skipped: int64(len(children.DroppedTags)), SkippedIDs: children.DroppedTags}
	report["PRO03/empty_tag_dropped"] = actors.Count{Skipped: int64(len(children.EmptyTags)), SkippedIDs: children.EmptyTags}
	report["profile_tag_value"] = actors.Count{Read: int64(children.TagValuesRead), Written: int64(children.TagValuesWritten), Skipped: int64(len(children.DuplicateTags)), SkippedIDs: children.DuplicateTags}
	return errors.Join(err, json.Unmarshal(children.ReferenceOutcomes, &report))
}

// nameBlankProfiles gives an entity whose source display name is empty or blank its handle as display name (a user,
// or a template body whose legacy About title was cleared); one with no handle keeps the blank name and the profile
// check stops.
func nameBlankProfiles(ctx context.Context, target pgx.Tx, profiles []profile) ([]uuid.UUID, error) {
	var blank []uuid.UUID
	for _, p := range profiles {
		if strings.TrimSpace(p.Title) == "" {
			blank = append(blank, p.Owner)
		}
	}
	if len(blank) == 0 {
		return nil, nil
	}
	rows, err := target.Query(ctx, `SELECT id,handle FROM entity WHERE id=ANY($1) AND handle IS NOT NULL`, blank)
	if err != nil {
		return nil, err
	}
	handles := map[uuid.UUID]string{}
	var id uuid.UUID
	var handle string
	if _, err = pgx.ForEachRow(rows, []any{&id, &handle}, func() error {
		handles[id] = handle
		return nil
	}); err != nil {
		return nil, err
	}
	var named []uuid.UUID
	for i := range profiles {
		if h, ok := handles[profiles[i].Owner]; ok && strings.TrimSpace(profiles[i].Title) == "" {
			profiles[i].Title = h
			named = append(named, profiles[i].Owner)
		}
	}
	return named, nil
}
