package actors

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/spine"
)

// MintHandles runs the prepass for one family's intents against the handles already held in the target and
// writes each minted handle back into its intent's MintInput, counting served-URL changes.
func MintHandles(ctx context.Context, target pgx.Tx, intents []spine.PreparedHandleIntent, report Report) error {
	proposal, err := spine.PrepareHandles(ctx, target, intents)
	if err != nil {
		return err
	}
	changed := report["handle/served_url"]
	for _, handle := range proposal.Handles {
		if handle.Intent.Source.Table != "contribution" && *handle.Intent.MintInput != handle.Handle {
			changed.AlteredIDs = append(changed.AlteredIDs, handle.Intent.EntityID)
		}
		*handle.Intent.MintInput = handle.Handle
	}
	if len(changed.AlteredIDs) > 0 {
		report["handle/served_url"] = changed
	}
	return nil
}

// RegisterProfiles records in the shared import_profile_source which legacy profile carries each imported entity's
// About; the generic profile pass (about.Import, after every entity family) writes them all.
func RegisterProfiles(ctx context.Context, target pgx.Tx, owners map[uuid.UUID]uuid.UUID) error {
	payload, err := json.Marshal(owners)
	if err != nil {
		return err
	}
	_, err = target.Exec(ctx, `INSERT INTO import_profile_source(entity_id,profile_id)
 SELECT key::uuid,value::uuid FROM jsonb_each_text($1::jsonb)`, string(payload))
	return err
}
