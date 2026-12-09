package main

import (
	"context"
	"maps"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/about"
	"github.com/alkem-io/server-go/cmd/importer/accounts"
	"github.com/alkem-io/server-go/cmd/importer/activity"
	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/cmd/importer/apikeys"
	"github.com/alkem-io/server-go/cmd/importer/catalogues"
	"github.com/alkem-io/server-go/cmd/importer/files"
	"github.com/alkem-io/server-go/cmd/importer/membership"
	"github.com/alkem-io/server-go/cmd/importer/notifications"
	"github.com/alkem-io/server-go/cmd/importer/posts"
	"github.com/alkem-io/server-go/cmd/importer/rooms"
	"github.com/alkem-io/server-go/cmd/importer/spaces"
	"github.com/alkem-io/server-go/cmd/importer/spine"
	"github.com/alkem-io/server-go/cmd/importer/templates"
	"github.com/alkem-io/server-go/internal/config"
)

var registry = []struct {
	name string
	load actors.Family
}{
	{"actors", actors.PlanActors},
	{"spaces", spaces.Import},
	{"catalogues", catalogues.Import},
	{"templates", templates.Import},
	{"template_bodies", spaces.ImportBodies},
	{"virtualcontributors", nil},
	{"catalogue_references", catalogues.ImportReferences},
	{"accounts", accounts.Import},
	{"membership", membership.Import},
	{"credentials", actors.Credentials},
	{"posts", nil},
	{"courtesy_offers", membership.CourtesyOffers}, // MEM10: on the documents posts published
	{"rooms", rooms.Import},
	// File attribution reuses actors already parked by membership or audit.
	{"audit", func(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
		if err := actors.ImportJSON(ctx, source, target, report, notifications.AuditSourceSQL, notifications.AuditPrepareSQL+spine.ParkMissingUsersSQL+notifications.AuditWriteSQL, "import_audit_report"); err != nil {
			return err
		}
		return report.ReadOutcomes(ctx, target, `SELECT 'audit_entry',id,false,refusal FROM import_audit_refusals`)
	}},
	{"profiles", about.Import},
	{"post_scalars", posts.Scalars},
	{"files", nil},
	{"room_history", nil},
	{"room_agents", rooms.BindAgents},
	{"notifications", nil},
	{"notification_partitions", func(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
		return actors.ImportJSON(ctx, source, target, report, notifications.PartitionSourceSQL, notifications.PreparePartitionsSQL, "import_partition_report")
	}},
	{"notification_inbox", nil},
	{"push", func(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
		return actors.ImportJSON(ctx, source, target, report, notifications.PushSourceSQL, notifications.PushWriteSQL, "import_push_report")
	}},
	{"config", func(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
		return actors.ImportJSON(ctx, source, target, report, notifications.ConfigSourceSQL, notifications.ConfigWriteSQL, "import_config_report")
	}},
	{"apikeys", apikeys.Import},
	{"rewrite_content", func(ctx context.Context, _, target pgx.Tx, report actors.Report) error {
		return files.RewriteContent(ctx, target, report)
	}},
	{"sync_room_names", func(ctx context.Context, _, target pgx.Tx, report actors.Report) error {
		if _, err := target.Exec(ctx, rooms.SyncNamesSQL+files.ProfileSlotsSQL); err != nil {
			return err
		}
		rows, err := target.Query(ctx, files.ProfileAvatarLocatorsSQL)
		if err != nil {
			return err
		}
		var ownerType string
		var written int64
		_, err = pgx.ForEachRow(rows, []any{&ownerType, &written}, func() error {
			report["mxc_avatar/"+ownerType] = actors.Count{Written: written}
			return nil
		})
		return err
	}},
	{"activity", activity.Import},
	{"check_file_owners", func(ctx context.Context, _, target pgx.Tx, _ actors.Report) error {
		return files.CheckOneOwner(ctx, target)
	}},
}

func registeredFamilies(inputs actors.Inputs, timezone string, inbox config.Inbox) []actors.Family {
	families := make([]actors.Family, 0, len(registry))
	for _, family := range registry {
		switch family.name {
		case "virtualcontributors":
			family.load = inputs.PersonaKeys.Import
		case "files":
			family.load = func(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
				if inputs.Synapse != nil {
					if err := rooms.StageHistory(ctx, source, inputs.Synapse, target); err != nil {
						return err
					}
				}
				copied, err := files.Import(ctx, source, target, inputs.FileStorage, inputs.LegacyStorage, inputs.Synapse != nil)
				if err != nil {
					return err
				}
				maps.Copy(report, copied.Counts)
				report["file"] = actors.Count{Read: int64(copied.SourceFiles),
					Written: int64(copied.FilesWritten - len(copied.CopyIDs) - len(copied.PictureIDs) - len(copied.InlineIDs))}
				report["canonical_file"] = actors.Count{Written: int64(copied.FilesWritten)}
				report["file_ref"] = actors.Count{Read: int64(copied.SourceReferences), Written: int64(copied.ReferencesWritten)}
				report["import_created_file/copy"] = actors.Count{Written: int64(len(copied.CopyIDs)), AlteredIDs: copied.CopyIDs}
				report["import_created_file/picture"] = actors.Count{Written: int64(len(copied.PictureIDs)), AlteredIDs: copied.PictureIDs}
				report["import_created_file/inline"] = actors.Count{Written: int64(len(copied.InlineIDs)), AlteredIDs: copied.InlineIDs}
				for reason, ids := range copied.Losses {
					report.Refuse("file_source_loss/"+reason, reason, ids...)
				}
				return nil
			}
		case "posts":
			family.load = posts.Family(inputs.Synapse, timezone)
		case "notification_inbox":
			family.load = notifications.Inbox(inbox)
		case "room_history":
			family.load = func(ctx context.Context, _, target pgx.Tx, report actors.Report) error {
				if inputs.Synapse != nil {
					return rooms.History(ctx, target, report)
				}
				rows, err := target.Query(ctx, `SELECT source_id FROM import_entity_ids WHERE source_table='room' ORDER BY source_id`)
				if err != nil {
					return err
				}
				ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
				if err != nil {
					return err
				}
				report["EXT01/capture"] = actors.Count{Read: int64(len(ids))}
				report.Refuse("EXT01/capture", "missing_synapse_capture", ids...)
				return nil
			}
		}
		if family.load != nil {
			families = append(families, family.load)
		}
	}
	return families
}
