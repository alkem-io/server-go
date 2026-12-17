package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (s *Store) LoadPublicConfig(ctx context.Context) (app.ConfigDocument, error) {
	q := unboundQueries(s.source)
	rows, err := q.LoadPublicConfig(ctx)
	if err != nil {
		return app.ConfigDocument{}, fmt.Errorf("read public config: %w", mapErr(err))
	}
	var platform sqlc.LoadPublicConfigRow
	capabilities := []app.ConfigCapability{}
	activity := []app.ConfigActivityKind{}
	notifications := []app.ConfigNotificationKind{}
	for _, row := range rows {
		switch {
		case row.CapabilityValue != nil:
			capability, err := (publicCapability{Value: *row.CapabilityValue, Description: row.CapabilityDescription, Settings: row.CapabilitySettings}).decode()
			if err != nil {
				return app.ConfigDocument{}, err
			}
			capabilities = append(capabilities, capability)
		case row.ActivityKind != "":
			activity = append(activity, app.ConfigActivityKind{Type: row.ActivityKind, PayloadSchema: row.PayloadSchema})
		case row.NotificationKind != "":
			var purpose app.ConfigNotificationKind
			if err := json.Unmarshal(row.NotificationOptions, &purpose); err != nil {
				return app.ConfigDocument{}, fmt.Errorf("notification purpose %q: %w", row.NotificationKind, err)
			}
			purpose.Type, purpose.PayloadSchema = row.NotificationKind, row.PayloadSchema
			purpose.Category = strings.ToUpper(purpose.Category)
			notifications = append(notifications, purpose)
		default:
			platform = row
		}
	}
	if platform.PlatformID == uuid.Nil {
		return app.ConfigDocument{}, domain.ErrNotFound
	}
	engines, err := q.ReadPublicAIEngines(ctx)
	if err != nil {
		return app.ConfigDocument{}, fmt.Errorf("read public AI engines: %w", mapErr(err))
	}
	document := app.ConfigDocument{PlatformID: platform.PlatformID, AssistantCapabilities: capabilities,
		Storage: app.ConfigStorageLimits{AllowedMime: platform.StorageAllowedMime, MaxFileSize: platform.StorageMaxFileSize}}
	document.AIEngines = make([]app.ConfigAIEngine, 0, len(engines))
	for _, row := range engines {
		engine := app.ConfigAIEngine{}
		if err := json.Unmarshal(row.ModelCard, &engine); err != nil {
			return app.ConfigDocument{}, fmt.Errorf("AI engine %q: %w", row.Name, err)
		}
		engine.Name, engine.DisplayName, engine.Enabled, engine.Capabilities = row.Name, row.DisplayName, row.Enabled, row.Capabilities
		document.AIEngines = append(document.AIEngines, engine)
	}
	policy := s.deployment.Public
	document.Languages = policy.Languages
	document.DefaultLanguage = policy.DefaultLanguage
	document.Features, _ = json.Marshal(policy.Features)
	if err := json.Unmarshal(platform.IframeAllowlist, &document.IframeAllowlist); err != nil {
		return app.ConfigDocument{}, fmt.Errorf("decode iframeAllowlist: %w", err)
	}
	if err := json.Unmarshal(platform.NotificationEmailBlacklist, &document.NotificationEmailBlacklist); err != nil {
		return app.ConfigDocument{}, fmt.Errorf("decode platform email blacklist: %w", err)
	}
	if err := json.Unmarshal(platform.VisualConstraints, &document.VisualConstraints); err != nil {
		return app.ConfigDocument{}, fmt.Errorf("decode visual constraints: %w", err)
	}
	document.EntitlementCatalog = platform.EntitlementCatalog
	document.Logo = platform.Logo
	document.Pointers = app.ConfigPointers{ForumSpace: platform.ForumSpace, ReleasesCategory: platform.ReleasesCategory,
		GuidanceVirtualContributor: platform.GuidanceVirtualContributor, Licensing: entity.LicensingID}
	slices.SortFunc(activity, func(a, b app.ConfigActivityKind) int { return cmp.Compare(a.Type, b.Type) })
	// a legacy kind several facts share (contribution and framing) is one activity type
	document.ActivityKinds = slices.CompactFunc(activity, func(a, b app.ConfigActivityKind) bool { return a.Type == b.Type })
	slices.SortFunc(notifications, func(a, b app.ConfigNotificationKind) int { return cmp.Compare(a.Type, b.Type) })
	document.NotificationKinds = notifications
	return document, nil
}

type publicCapability struct {
	Value       string
	Description *string
	Settings    json.RawMessage
}

func (c publicCapability) decode() (app.ConfigCapability, error) {
	var settings struct {
		DisplayName string `json:"display_name"`
		Kind        string
	}
	if err := json.Unmarshal(c.Settings, &settings); err != nil {
		return app.ConfigCapability{}, err
	}
	if c.Value == "" || settings.DisplayName == "" {
		return app.ConfigCapability{}, fmt.Errorf("assistant capability %q requires a name and display_name", c.Value)
	}
	switch settings.Kind {
	case "READ", "WRITE_ADDITIVE", "WRITE_DESTRUCTIVE":
	default:
		return app.ConfigCapability{}, fmt.Errorf("assistant capability %q has invalid kind %q", c.Value, settings.Kind)
	}
	return app.ConfigCapability{Name: c.Value, DisplayName: settings.DisplayName, Description: c.Description, Kind: settings.Kind}, nil
}
