package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/reporting"
)

// RegistryData is the result of LoadRegistry: the validated runtime state of all
// S18 registry tables. It is not a Go granting rule — authz stays in SQL.
type RegistryData struct {
	FileStagingGrace    time.Duration
	FileProcessing      app.FileProcessing
	ProducerKinds       []string
	reportingKinds      map[string]bool // producers freeze facts even when the subscription is disabled
	roomActivity        map[[3]string]kind.RoomActivitySource
	vcSubjects          map[string]string
	vcHistory           map[string]vcHistory     // each enabled engine's declared history capabilities
	OutboxPublishMaxAge map[string]time.Duration // optional per-kind max age from attribute_type.options.publish_max_age_seconds
	outboxRetention     map[string]outboxPublishedRetention
	outboxReplay        map[string]map[string]bool
	Bindings            []kind.Binding // from attribute_type rows with kind='outbox'
	Schemas             *kind.Schemas  // every attribute_type.value_schema, compiled
	meta                *metaCatalog   // ReadMeta's definitions per entity type
	typeOptions         map[app.AuthorizationEntityType]map[string]json.RawMessage
	lendingTypes        map[string]bool
	actorTypes          map[string]bool
	adminActorKinds     map[app.AuthorizationEntityType]app.AuthorizationPrivilege
	fieldPolicy         map[app.AuthorizationEntityType]app.NodeDetails
	matrixSpaceTypes    []sqlc.AuthzEntityType
	matrixFieldTypes    []sqlc.AuthzEntityType
	matrixFields        []string
	matrixPrivileges    []string
	accountHostRule     sqlc.NullAuthzPrivilege
	referenceSources    map[string][]selfReferenceSource

	notificationPurposes []app.NotificationPurpose
}

type selfReferenceSource struct {
	entityType    string
	table, column string
}

func (r *RegistryData) loadReferenceSources(entityType string, raw json.RawMessage) error {
	var options map[string]struct{ Self []string }
	if err := json.Unmarshal(raw, &options); err != nil {
		return fmt.Errorf("registry: %s reference_sources: %w", entityType, err)
	}
	for field, source := range options {
		if len(source.Self) != 2 {
			return fmt.Errorf("registry: %s.%s reference source requires a table and column", entityType, field)
		}
		if !slices.Contains(pageReferenceSourceSlots, [2]string(source.Self)) {
			return fmt.Errorf("registry: %s.%s: unsupported reference source %s.%s", entityType, field, source.Self[0], source.Self[1])
		}
		r.referenceSources[field] = append(r.referenceSources[field], selfReferenceSource{entityType, source.Self[0], source.Self[1]})
	}
	return nil
}

func (r RegistryData) ValidateMentionableActorKinds(kinds []string) error {
	for _, name := range kinds {
		if !r.actorTypes[name] {
			return fmt.Errorf("core.matrix.mentionable_actor_kinds: %q is not an actor kind", name)
		}
	}
	return nil
}

// TypeOption returns a stored startup option. The returned bytes are read-only.
func (r RegistryData) TypeOption(entityType app.AuthorizationEntityType, name string) json.RawMessage {
	return r.typeOptions[entityType][name]
}

// LoadRegistry compiles the installed declarations and validates Core's consumer wiring.
func LoadRegistry(ctx context.Context, source interface{ Unbound() pgscope.Unbound }, mirror kind.Mirror, coreHandlers map[string]app.ConsumerHandler) (RegistryData, error) {
	if coreHandlers == nil {
		return RegistryData{}, fmt.Errorf("registry: Core load requires a handler map")
	}
	return loadRegistry(ctx, source.Unbound(), mirror, coreHandlers)
}

// LoadRegistryDeclarations compiles the declarations for a process that runs no consumers.
func LoadRegistryDeclarations(ctx context.Context, source interface{ Unbound() pgscope.Unbound }, mirror kind.Mirror) (RegistryData, error) {
	return loadRegistry(ctx, source.Unbound(), mirror, nil)
}

func loadRegistry(ctx context.Context, q pgscope.Unbound, mirror kind.Mirror, coreHandlers map[string]app.ConsumerHandler) (RegistryData, error) {
	attrTypes, err := q.LoadRegistryAttributeTypes(ctx)
	if err != nil {
		return RegistryData{}, fmt.Errorf("registry: load attribute_type: %w", err)
	}
	schemas, purposes, err := compileRegistryAttributes(attrTypes)
	if err != nil {
		return RegistryData{}, fmt.Errorf("registry: %w", err)
	}

	// ── handler existence ─────────────────────────────────
	if err := kind.Verify(mirror); err != nil {
		return RegistryData{}, fmt.Errorf("registry: %w", err)
	}

	// ── outbox kind bindings (from attribute_type.kind='outbox') ────────────
	outboxRows, err := q.LoadRegistryOutboxKinds(ctx)
	if err != nil {
		return RegistryData{}, fmt.Errorf("registry: load outbox kinds: %w", err)
	}
	registry, err := parseOutboxRegistry(outboxRows, coreHandlers)
	if err != nil {
		return RegistryData{}, err
	}
	if err := registry.loadVCEngines(ctx, q); err != nil {
		return RegistryData{}, err
	}

	registry.Schemas, registry.notificationPurposes = schemas, purposes
	if err := registry.loadEntityDeclarations(ctx, q); err != nil {
		return RegistryData{}, err
	}
	if err := loadFilePolicy(ctx, q, &registry); err != nil {
		return RegistryData{}, err
	}
	var visuals []app.VisualConstraint
	if raw := registry.TypeOption("platform", "visual_constraints"); len(raw) > 0 {
		if err := json.Unmarshal(raw, &visuals); err != nil {
			return RegistryData{}, fmt.Errorf("registry: load visual constraints: %w", err)
		}
	}
	if len(visuals) == 0 {
		return RegistryData{}, fmt.Errorf("registry: platform.visual_constraints is required")
	}
	profileSlots, profileSlotNames := metaProfileSlots(visuals)
	definitions, err := q.LoadMetaDefinitions(ctx, profileSlotNames)
	if err != nil {
		return RegistryData{}, fmt.Errorf("registry: load meta definitions: %w", err)
	}
	if registry.meta, err = newMetaCatalog(definitions, profileSlots); err != nil {
		return RegistryData{}, fmt.Errorf("registry: %w", err)
	}
	return registry, nil
}

func (r *RegistryData) loadEntityDeclarations(ctx context.Context, q pgscope.Unbound) error {
	// The picker obeys the same direct rule as Space.can.update.
	hostRule, err := q.LoadRegistryDirectReadRule(ctx, sqlc.LoadRegistryDirectReadRuleParams{
		EntityType: sqlc.AuthzEntityTypeSpace, RuleName: "update", RuleContext: "Space", Resource: "self",
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("registry: account host rule: %w", err)
	}
	r.accountHostRule = sqlc.NullAuthzPrivilege{AuthzPrivilege: hostRule, Valid: err == nil}
	types, err := q.LoadRegistryTypeOptions(ctx, []string{string(sqlc.AuthzEntityTypeDocument)})
	if err != nil {
		return fmt.Errorf("registry: load entity type options: %w", err)
	}
	r.referenceSources = make(map[string][]selfReferenceSource)
	r.typeOptions = make(map[app.AuthorizationEntityType]map[string]json.RawMessage, len(types))
	r.fieldPolicy = make(map[app.AuthorizationEntityType]app.NodeDetails)
	r.lendingTypes = make(map[string]bool)
	r.actorTypes = make(map[string]bool)
	r.adminActorKinds = make(map[app.AuthorizationEntityType]app.AuthorizationPrivilege)
	for _, row := range types {
		entityType := app.AuthorizationEntityType(row.EntityType)
		policy := r.fieldPolicy[entityType]
		if row.Field != "" {
			if row.MatrixSpace {
				r.matrixFieldTypes = append(r.matrixFieldTypes, row.EntityType)
				r.matrixFields = append(r.matrixFields, row.Field)
				r.matrixPrivileges = append(r.matrixPrivileges, row.Privilege)
			}
			if policy.ReadFieldPrivileges == nil {
				policy.ReadFieldPrivileges = make(map[string]string)
			}
			policy.ReadFieldPrivileges[row.Field] = row.Privilege
			r.fieldPolicy[entityType] = policy
			continue
		}
		r.lendingTypes[string(row.EntityType)] = row.CanLend
		r.actorTypes[string(row.EntityType)] = row.IsActor
		if row.IsActor && row.AdminListPrivilege.Valid {
			r.adminActorKinds[entityType] = app.AuthorizationPrivilege(row.AdminListPrivilege.AuthzPrivilege)
		}
		if row.MatrixSpace {
			r.matrixSpaceTypes = append(r.matrixSpaceTypes, row.EntityType)
		}
		if row.ReadMetaFields != nil {
			policy.ReadMetaFields = row.ReadMetaFields
			r.fieldPolicy[entityType] = policy
		}
		var options map[string]json.RawMessage
		if err := json.Unmarshal(row.Options, &options); err != nil {
			return fmt.Errorf("registry: %s options: %w", row.EntityType, err)
		}
		r.typeOptions[entityType] = options
		if raw := options["reference_sources"]; len(raw) != 0 {
			if err := r.loadReferenceSources(string(row.EntityType), raw); err != nil {
				return err
			}
		}
	}
	return nil
}

// outboxOptions matches the attribute_type.options schema for kind='outbox'.
type outboxPublishedRetention struct {
	maxAge             time.Duration
	pending            bool
	unverified         bool
	notificationIntake bool
}

type outboxOptions struct {
	Bindings             map[string]outboxCapabBnd `json:"bindings"`
	PendingCapabilities  []string                  `json:"pending_capabilities"`
	PublishMaxAgeSeconds json.RawMessage           `json:"publish_max_age_seconds"`
	Replay               struct{ Enabled bool }    `json:"replay"`
	Retention            struct {
		PublishedMaxAgeSeconds json.RawMessage `json:"published_max_age_seconds"`
	} `json:"retention"`
	Producer struct {
		RoomSend *kind.RoomActivitySource `json:"room_send"`
	} `json:"producer"`
}

type outboxCapabBnd struct {
	Owner         string          `json:"owner"`
	Handler       string          `json:"handler"`
	Class         string          `json:"class"`
	Replay        bool            `json:"replay"`
	DeliverNew    bool            `json:"deliver_new"`
	Retention     json.RawMessage `json:"retention"`
	MissingSource json.RawMessage `json:"missing_source"`
}

func parseOutboxRegistry(rows []sqlc.LoadRegistryOutboxKindsRow, coreHandlers map[string]app.ConsumerHandler) (RegistryData, error) {
	out := RegistryData{
		Bindings:            []kind.Binding{},
		ProducerKinds:       []string{},
		reportingKinds:      map[string]bool{},
		OutboxPublishMaxAge: map[string]time.Duration{},
		outboxRetention:     map[string]outboxPublishedRetention{},
		roomActivity:        map[[3]string]kind.RoomActivitySource{},
		outboxReplay:        map[string]map[string]bool{},
	}
	for _, row := range rows {
		var opts outboxOptions
		if err := json.Unmarshal(row.Options, &opts); err != nil {
			return RegistryData{}, fmt.Errorf("registry: outbox kind %s: bad options: %w", row.Kind, err)
		}
		if maxAge, ok, err := parsePublishMaxAge(opts.PublishMaxAgeSeconds); err != nil {
			return RegistryData{}, fmt.Errorf("registry: outbox kind %s: publish_max_age_seconds: %w", row.Kind, err)
		} else if ok {
			out.OutboxPublishMaxAge[row.Kind] = maxAge
		}
		if maxAge, ok, err := parsePublishMaxAge(opts.Retention.PublishedMaxAgeSeconds); err != nil {
			return RegistryData{}, fmt.Errorf("registry: outbox kind %s: published_max_age_seconds: %w", row.Kind, err)
		} else if ok {
			if publishAge := out.OutboxPublishMaxAge[row.Kind]; publishAge == 0 || publishAge > maxAge {
				return RegistryData{}, fmt.Errorf("registry: outbox kind %s: published_max_age_seconds requires publish_max_age_seconds no greater than itself", row.Kind)
			}
			out.outboxRetention[row.Kind] = outboxPublishedRetention{
				maxAge: maxAge, pending: len(opts.PendingCapabilities) > 0,
			}
		}
		out.ProducerKinds = append(out.ProducerKinds, row.Kind)
		if err := out.addRoomActivitySource(row.Kind, opts.Producer.RoomSend); err != nil {
			return RegistryData{}, err
		}
		for capability, bnd := range opts.Bindings {
			binding, err := parseOutboxBinding(capability, bnd, coreHandlers)
			if err != nil {
				return RegistryData{}, fmt.Errorf("registry: outbox kind %s capability %s: %w", row.Kind, capability, err)
			}
			binding.Kind = row.Kind
			out.Bindings = append(out.Bindings, binding)
			if capability == reporting.Capability {
				out.reportingKinds[row.Kind] = true
			}
		}
		if destinations := opts.replayDestinations(out.outboxRetention[row.Kind].maxAge); destinations != nil {
			out.outboxReplay[row.Kind] = destinations
		}
	}
	out.classifyOutboxRetention()
	return out, nil
}

func (r *RegistryData) addRoomActivitySource(wire string, source *kind.RoomActivitySource) error {
	if source == nil {
		return nil
	}
	if source.RoomKind == "" || source.OwnerType == "" {
		return fmt.Errorf("registry: outbox kind %s: invalid room_send path", wire)
	}
	key := [3]string{source.RoomKind, source.OwnerType, source.ParentType}
	for other := range r.roomActivity {
		if other[0] == key[0] && other[1] == key[1] && (other[2] == "" || key[2] == "" || other[2] == key[2]) {
			return fmt.Errorf("registry: outbox kind %s: overlapping room_send path", wire)
		}
	}
	source.Kind = wire
	r.roomActivity[key] = *source
	return nil
}

// Replay republishes the original fact to every binding, so one unqualified binding rules out the kind.
func (o outboxOptions) replayDestinations(publishedAge time.Duration) map[string]bool {
	if !o.Replay.Enabled || len(o.PendingCapabilities) != 0 || publishedAge <= 0 || len(o.Bindings) == 0 {
		return nil
	}
	destinations := make(map[string]bool, len(o.Bindings))
	for capability, binding := range o.Bindings {
		if !binding.Replay {
			return nil
		}
		destinations[capability] = true
	}
	return destinations
}

// DisableOutboxBindings removes optional consumers from startup and from expiry accounting.
func (r *RegistryData) DisableOutboxBindings(disabled ...string) {
	if len(disabled) == 0 {
		return
	}
	r.Bindings = slices.DeleteFunc(slices.Clone(r.Bindings), func(b kind.Binding) bool {
		return slices.Contains(disabled, b.Capability)
	})
	for _, destinations := range r.outboxReplay {
		for _, capability := range disabled {
			delete(destinations, capability)
		}
	}
	r.classifyOutboxRetention()
}

func (r *RegistryData) classifyOutboxRetention() {
	for wire, retention := range r.outboxRetention {
		retention.notificationIntake = false
		retention.unverified = retention.pending
		r.outboxRetention[wire] = retention
	}
	// Notification intake can prove only its own binding complete.
	for _, binding := range r.Bindings {
		retention, ok := r.outboxRetention[binding.Kind]
		if !ok {
			continue
		}
		if binding.Capability == "notifications" {
			retention.notificationIntake = true
		} else {
			retention.unverified = true
		}
		r.outboxRetention[binding.Kind] = retention
	}
}

func parsePublishMaxAge(raw json.RawMessage) (time.Duration, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, false, fmt.Errorf("must be a positive integer")
	}
	seconds, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil || seconds <= 0 || seconds > math.MaxInt64/int64(time.Second) {
		return 0, false, fmt.Errorf("must be a positive representable integer number of seconds")
	}
	return time.Duration(seconds) * time.Second, true, nil
}

func parseOutboxBinding(capability string, bnd outboxCapabBnd, handlers map[string]app.ConsumerHandler) (kind.Binding, error) {
	if bnd.Owner == "core" && (bnd.Handler == "" || handlers != nil && handlers[bnd.Handler] == nil) {
		return kind.Binding{}, fmt.Errorf("core capability handler %q is not registered in this binary", bnd.Handler)
	}
	policy, err := bindingMissingSource(bnd, handlers)
	if err != nil {
		return kind.Binding{}, err
	}
	if capability == "activity" {
		if _, err := parseActivityRetention(bnd.Retention); err != nil {
			return kind.Binding{}, fmt.Errorf("activity retention: %w", err)
		}
	}
	return kind.Binding{Capability: capability, Owner: bnd.Owner, Handler: bnd.Handler, Replayable: bnd.Replay, DeliverNew: bnd.DeliverNew, MissingSource: policy}, nil
}

func bindingMissingSource(bnd outboxCapabBnd, handlers map[string]app.ConsumerHandler) (kind.MissingSourcePolicy, error) {
	if len(bnd.MissingSource) == 0 {
		return "", nil
	}
	var policy kind.MissingSourcePolicy
	if err := json.Unmarshal(bnd.MissingSource, &policy); err != nil || policy == "" || !policy.Valid() {
		return "", fmt.Errorf("missing_source must be quarantine or destination_receipt")
	}
	if policy == kind.MissingSourceDestinationReceipt {
		if bnd.Class != "command" {
			return "", fmt.Errorf("destination_receipt requires its declared command handler")
		}
		if _, ok := handlers[bnd.Handler].(app.CommandReceiptHandler); handlers != nil && bnd.Owner == "core" && !ok {
			return "", fmt.Errorf("handler %q does not support receipt-only inspection", bnd.Handler)
		}
	}
	return policy, nil
}

func parseActivityRetention(raw json.RawMessage) (*int64, error) {
	if policy := bytes.TrimSpace(raw); len(policy) == 0 || bytes.Equal(policy, []byte("null")) {
		return nil, fmt.Errorf("activity activation max_age is unset")
	}
	var retention struct {
		Source               string `json:"source"`
		DeliveryOnActivation struct {
			MaxAge         json.RawMessage `json:"max_age"`
			ExpiredOutcome string          `json:"expired_outcome"`
		} `json:"delivery_on_activation"`
	}
	if err := json.Unmarshal(raw, &retention); err != nil {
		return nil, fmt.Errorf("invalid activation policy: %w", err)
	}
	if age := bytes.TrimSpace(retention.DeliveryOnActivation.MaxAge); len(age) == 0 || bytes.Equal(age, []byte("null")) {
		return nil, fmt.Errorf("activity activation max_age is unset")
	}
	if string(retention.DeliveryOnActivation.MaxAge) == `"all-retained"` {
		return nil, nil
	}
	seconds, err := strconv.ParseInt(string(retention.DeliveryOnActivation.MaxAge), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("activation max_age requires all-retained or positive representable integer seconds")
	}
	return &seconds, nil
}

func compileRegistryAttributes(attrTypes []sqlc.LoadRegistryAttributeTypesRow) (*kind.Schemas, []app.NotificationPurpose, error) {
	schemaRows := map[string][]byte{}
	inputRefs := map[string]json.RawMessage{}
	var purposes []app.NotificationPurpose
	for _, a := range attrTypes {
		if a.ValueSchema != nil {
			schemaRows[a.Namespace+"/"+a.Name] = a.ValueSchema
		}
		if a.InputSchemaRef != nil {
			inputRefs[a.Namespace+"/"+a.Name] = a.InputSchemaRef
		}
		if a.Kind == "notification" {
			purpose := app.NotificationPurpose{ID: a.ID, Name: a.Name}
			if err := json.Unmarshal(a.NotificationOptions, &purpose); err != nil {
				return nil, nil, fmt.Errorf("notification purpose %s.%s: %w", a.Namespace, a.Name, err)
			}
			purposes = append(purposes, purpose)
		}
	}
	schemas, err := kind.CompileSchemas(schemaRows)
	if err != nil {
		return nil, nil, err
	}
	if err := schemas.ResolveInputRefs(inputRefs); err != nil {
		return nil, nil, err
	}

	return schemas, purposes, nil
}

// loadVCEngines reads the enabled engines' subjects and their declared history capabilities.
func (r *RegistryData) loadVCEngines(ctx context.Context, q pgscope.Unbound) error {
	engines, err := q.EnabledVCSubjects(ctx)
	if err != nil {
		return fmt.Errorf("registry: load VC engine subjects: %w", err)
	}
	r.vcSubjects = make(map[string]string, len(engines))
	r.vcHistory = make(map[string]vcHistory, len(engines))
	for _, engine := range engines {
		r.vcSubjects[engine.Name] = engine.Subject
		r.ProducerKinds = append(r.ProducerKinds, engine.Subject)
		var declared vcHistory
		if err := json.Unmarshal(engine.Capabilities, &declared); err != nil {
			return fmt.Errorf("registry: VC engine %s capabilities: %w", engine.Name, err)
		}
		r.vcHistory[engine.Name] = declared
	}
	return nil
}

// vcHistory is what an engine declares about the conversation history it reads: whether it reads any, and whether
// the commented post's description leads it.
type vcHistory struct {
	Read           bool `json:"history"`
	EntityContents bool `json:"entity_contents"`
}
