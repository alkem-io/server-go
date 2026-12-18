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
	"github.com/alkem-io/server-go/internal/bootstrap"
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
	owners, kinds, repairs := map[uuid.UUID]uuid.UUID{}, map[uuid.UUID]string{}, map[uuid.UUID]string{}
	tutorialPosts := map[uuid.UUID]bool{}
	rows, err := target.Query(ctx, `SELECT o.entity_id,o.profile_id,e.entity_type::text,
 EXISTS(SELECT FROM import_entity_ids i WHERE i.target_id=o.entity_id AND i.source_table='template_content_space'),
 e.entity_type='post' AND EXISTS(SELECT FROM template_default d
   JOIN entity body ON body.parent_id=d.template_id AND body.entity_type='space'
   WHERE d.owner_entity_id=platform_id() AND d.slot='tutorials' AND body.id=e.parent_id)
 FROM import_profile_source o JOIN entity e ON e.id=o.entity_id`)
	if err != nil {
		return err
	}
	var owner, id uuid.UUID
	var kind string
	var templateBody, tutorialPost bool
	if _, err = pgx.ForEachRow(rows, []any{&owner, &id, &kind, &templateBody, &tutorialPost}, func() error {
		owners[owner], kinds[owner] = id, kind
		switch {
		case kind == "user":
			repairs[owner] = userHandleAsDisplayName
		case templateBody:
			repairs[owner] = templateBodyHandleAsDisplayName
		}
		if tutorialPost {
			tutorialPosts[owner] = true
		}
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
	if err := repairProfiles(ctx, target, profiles, repairs, tutorialPosts, report); err != nil {
		return err
	}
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

func repairProfiles(ctx context.Context, target pgx.Tx, profiles []profile, repairs map[uuid.UUID]string, tutorialPosts map[uuid.UUID]bool, report actors.Report) error {
	named, err := nameBlankProfiles(ctx, target, profiles, repairs)
	if err != nil {
		return err
	}
	for _, key := range []string{userHandleAsDisplayName, templateBodyHandleAsDisplayName} {
		report[key] = actors.Count{Written: int64(len(named[key])), AlteredIDs: named[key]}
	}
	return restoreTutorialMarkdown(profiles, tutorialPosts, report)
}

// Some legacy tutorial descriptions replaced every newline with a space. Restore the bundled Markdown only
// when the title and the exact flattened description match a post in the bound platform tutorial template.
func restoreTutorialMarkdown(profiles []profile, tutorialPosts map[uuid.UUID]bool, report actors.Report) error {
	if len(tutorialPosts) == 0 {
		return nil
	}
	templates, err := bootstrap.PlatformTemplates()
	if err != nil {
		return err
	}
	stock := map[string]*string{}
	for _, spec := range templates {
		if spec.Slot == "tutorials" {
			for _, post := range spec.Body.Posts {
				stock[post.Profile.Name] = post.Profile.Description
			}
		}
	}
	repaired := actors.Count{}
	for i := range profiles {
		p := &profiles[i]
		if description := stock[p.Title]; tutorialPosts[p.Owner] && p.Description != nil && description != nil &&
			*p.Description != *description && *p.Description == strings.ReplaceAll(*description, "\n", " ") {
			p.Description = description
			repaired.Written++
			repaired.AlteredIDs = append(repaired.AlteredIDs, p.Owner)
		}
	}
	if repaired.Written > 0 {
		report["PRO06/tutorial_markdown"] = repaired
	}
	return nil
}

// The blank-title repairs, by the report key that counts them. Only users and template bodies (a space template's
// content space, whose legacy About title may have been cleared) are repaired; any other blank title is left for the
// profile check to refuse.
const (
	userHandleAsDisplayName         = "USR01/handle_as_display_name"
	templateBodyHandleAsDisplayName = "PRO06/handle_as_display_name"
)

// nameBlankProfiles gives an entity in repairs whose source display name is empty or blank its handle as display name
// and returns the renamed entities by repair key; one with no handle keeps the blank name and the profile check stops.
func nameBlankProfiles(ctx context.Context, target pgx.Tx, profiles []profile, repairs map[uuid.UUID]string) (map[string][]uuid.UUID, error) {
	var blank []uuid.UUID
	for _, p := range profiles {
		if _, ok := repairs[p.Owner]; ok && strings.TrimSpace(p.Title) == "" {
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
	named := map[string][]uuid.UUID{}
	for i := range profiles {
		if h, ok := handles[profiles[i].Owner]; ok && strings.TrimSpace(profiles[i].Title) == "" {
			profiles[i].Title = h
			key := repairs[profiles[i].Owner]
			named[key] = append(named[key], profiles[i].Owner)
		}
	}
	return named, nil
}
