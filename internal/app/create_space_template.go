package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/logging"
)

func (s Creation) CreateTemplate(ctx context.Context, owner, author uuid.UUID, input NewTemplate) (uuid.UUID, error) {
	if err := validCreation(owner, author, input.Profile); err != nil {
		return uuid.Nil, err
	}
	id, body := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		settings := json.RawMessage("{}")
		switch input.Kind {
		case "space":
			settings = fmt.Appendf(nil, `{"level":%d}`, input.Level)
		case "classification":
		default:
			return domain.ErrInvalid
		}
		if err := tx.Template(ctx, NewEntity{id, owner, author, "template", input.Handle, input.Profile}, input.Kind, settings); err != nil {
			return err
		}
		if input.Kind == "space" {
			if _, err := writeSpaceBody(ctx, tx, NewEntity{body, id, author, "space", nil, input.Body.Profile}, nil, nil, input.Body, false, nil, nil); err != nil {
				return err
			}
		} else {
			settings, err := json.Marshal(map[string]string{"display_label": input.Profile.Name, "selection": "many"})
			if err != nil {
				return err
			}
			if _, err := tx.Choices(ctx, id, author, "classification", settings, input.Choices); err != nil {
				return err
			}
		}
		if input.Slot == "" {
			return nil
		}
		return tx.SetTemplateDefault(ctx, owner, input.Slot, id)
	})
	return id, err
}

func (s Creation) CreateSpace(ctx context.Context, parent, author uuid.UUID, input NewSpace) (uuid.UUID, error) {
	var root uuid.UUID
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		result, err := createSpace(ctx, tx, parent, author, input, s.Documents)
		if err == nil {
			root = result.Root
		}
		return err
	})
	return root, err
}

// createSpace is the one space factory: it copies the source template's tree under parent within
// the ('space','space') max_depth; for the public intent it applies the creation rule's gate, the plan and the roles.
func createSpace(ctx context.Context, tx CreationTx, parent, author uuid.UUID, input NewSpace, documents *DocumentService) (*CopyResult, error) {
	admitted, err := admitCreation(ctx, tx, parent, author, input)
	if err != nil {
		return nil, err
	}
	root := admitted.root
	if err := prepareSpaceRoot(root, parent, author, input); err != nil {
		return nil, err
	}
	copier := spaceCopier{tx: tx, documents: documents, author: author, origin: &admitted.template, admission: admitted.admission,
		result: &CopyResult{Root: root.Target}, public: input.Public, topLevel: input.Account != nil, explicit: input.Template != nil,
		strictRootDescription: input.Profile.Description != nil, keys: root.keys, copies: map[uuid.UUID]uuid.UUID{}, staged: input.staged}
	if input.Account != nil {
		copier.plans = func(ctx context.Context) error { return tx.AssignSpacePlans(ctx, root.Target, author, admitted.plan) }
	}
	kept, err := copier.planReferences(root) // decided on the capture, before the first write
	if err != nil {
		return nil, err
	}
	if err := copier.write(ctx, root, parent, input.Handle, input.Account, 0); err != nil {
		return nil, err
	}
	if err := copier.insertReferences(ctx, kept); err != nil {
		return nil, err
	}
	return copier.result, finishSpace(ctx, tx, input, admitted.admission, root.Target, author)
}

// spaceAdmitted is createSpace's admitted source; its document staging admits the same before reading any byte.
type spaceAdmitted struct {
	template  uuid.UUID
	root      *sourceNode
	admission SpaceAdmission
	plan      *uuid.UUID
}

func admitCreation(ctx context.Context, tx CreationTx, parent, author uuid.UUID, input NewSpace) (*spaceAdmitted, error) {
	template, root, err := spaceSource(ctx, tx, parent, input)
	if err != nil && !refused(err) {
		return nil, err
	}
	sourceErr := err // a refused source is told after the gate and the entitlement (admitSpace)
	gate := parent
	if input.Account != nil {
		gate = *input.Account
	}
	admission, err := tx.SpaceAdmission(ctx, gate, parent, template, author, input.Account)
	if err != nil {
		return nil, err
	}
	plan, err := admitSpace(ctx, tx, input, admission, sourceErr)
	if err != nil {
		return nil, err
	}
	if admission.Full {
		return nil, fmt.Errorf("parent %s is full: %w", parent, domain.ErrInvalid)
	}
	return &spaceAdmitted{template: template, root: root, admission: admission, plan: plan}, nil
}

// refused is a source the create refuses (unknown or missing, not ready, of the wrong kind), as against a failed read.
func refused(err error) bool {
	return errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrInvalid) || errors.Is(err, ErrValidation)
}

// spaceSource resolves the source template (the given one, else the slot) and captures its tree.
func spaceSource(ctx context.Context, tx CreationTx, parent uuid.UUID, input NewSpace) (uuid.UUID, *sourceNode, error) {
	slot := "subspace_default"
	if input.Account != nil {
		slot = "space_l0"
	}
	template, err := tx.SpaceTemplate(ctx, parent, slot, input.Template)
	var root *sourceNode
	switch {
	case err == nil && template.Kind != "space": // a bound default's kind is guarded at bind and on change (AKM06)
		err = &ValidationError{Message: "input.template: not a space template", Cause: ErrValidation}
	case err == nil && !template.Ready: // the canonical gate before a copy
		err = ErrTemplateNotReady
	case err == nil:
		root, err = captureSpaceTree(ctx, tx, template.ID, nil)
	}
	if input.Template == nil && (errors.Is(err, domain.ErrNotFound) || errors.Is(err, ErrTemplateNotReady)) {
		err = &TemplateDefaultUnavailable{Slot: slot, Err: err} // a missing or unready default
	}
	return template.ID, root, err
}

// prepareSpaceRoot checks the supplied overlay and applies it to the captured root.
func prepareSpaceRoot(root *sourceNode, parent, author uuid.UUID, input NewSpace) error {
	if input.Blueprint != nil {
		if err := checkSpaceOverlay(input.Blueprint, root.SourceSpace); err != nil {
			return err
		}
	}
	root.Body.Profile = overlayProfile(root.Body.Profile, input.Profile)
	if input.Tags != nil {
		root.Body.Tags = input.Tags
	}
	if input.Account != nil {
		root.Body.Facts["visibility"] = "active"
	}
	return validCreation(parent, author, root.Body.Profile)
}

// finishSpace writes a subspace's activity fact, or a top-level space's host roles; its plans were
// assigned as soon as its root existed (copier.plans).
func finishSpace(ctx context.Context, tx CreationTx, input NewSpace, admission SpaceAdmission, root, author uuid.UUID) error {
	if input.Account == nil {
		events, err := tx.ProducerEvents(ctx, "createSpace", root) // activity.subspace.created.v1
		if err != nil {
			return err
		}
		return enqueueCreation(ctx, tx, root, events)
	}
	if !input.Public || admission.Host == nil {
		return nil
	}
	for _, role := range []credential.Role{"member", "lead"} { // the hosting organisation (legacy account.service.ts:156-164)
		if err := tx.Grant(ctx, &credential.Credential{ActorID: *admission.Host, ResourceID: root, Role: role, IssuedBy: &author}); err != nil {
			return err
		}
	}
	return nil
}

// admitSpace answers the parent and depth for every caller and, for the public intent, the gate and a top-level space's
// plan, then a chosen template's READ, then the source refused at discovery: no
// slot failure is told before the gate and the entitlement, and a chosen template's kind or readiness only to its reader
// (S:space.defaults.service.ts:176-180); an unknown chosen template is NOT_FOUND.
func admitSpace(ctx context.Context, tx CreationTx, input NewSpace, admission SpaceAdmission, held error) (*uuid.UUID, error) {
	target := "space"
	if input.Account != nil {
		target = "account"
	}
	if admission.TargetType != target { // legacy getAccountOrFail / getSpaceOrFail, before the gate
		return nil, domain.ErrNotFound
	}
	if !admission.Live || admission.MaxDepth != nil && admission.Chain > *admission.MaxDepth {
		return nil, &ValidationError{Message: "input.parent: not a live space below the max_depth", Cause: ErrValidation}
	}
	if !input.Public {
		return nil, held
	}
	if !admission.Allowed {
		return nil, domain.ErrForbidden
	}
	var plan *uuid.UUID
	if input.Account != nil {
		plans, err := tx.SpacePlans(ctx, *input.Account)
		if err != nil {
			return nil, err
		}
		if plan, err = choosePlan(plans, input.Plan); err != nil {
			return nil, err
		}
	}
	// READ on a caller-chosen template only: a default is the system's choice
	// (S:domain/space/space.defaults/space.defaults.service.ts:171-185 against :186-222)
	if input.Template != nil && !admission.Readable && !errors.Is(held, domain.ErrNotFound) {
		return nil, domain.ErrForbidden
	}
	return plan, held
}

// choosePlan takes the given candidate, or the first available one; it never switches a given tier.
func choosePlan(plans []SpacePlan, given *uuid.UUID) (*uuid.UUID, error) {
	for _, plan := range plans {
		if given == nil && plan.Available || given != nil && plan.ID == *given {
			if !plan.Available {
				return nil, domain.ErrEntitlement
			}
			return &plan.ID, nil
		}
	}
	if given != nil {
		return nil, &ValidationError{Message: "input.plan: not a space plan of this account", Cause: ErrValidation}
	}
	return nil, domain.ErrEntitlement
}

func overlayProfile(source, supplied CreationProfile) CreationProfile {
	if supplied.Name != "" {
		source.Name = supplied.Name
	}
	if supplied.Tagline != nil {
		source.Tagline = supplied.Tagline
	}
	if supplied.Description != nil {
		source.Description = supplied.Description
	}
	return source
}

// sourceNode is one captured source space with its key n<position> in source order and the id of its copy.
type sourceNode struct {
	SourceSpace
	Key        string
	Target     uuid.UUID `json:"-"`
	Children   []*sourceNode
	References []SourceReference    // the root's: every captured entity's references
	keys       map[uuid.UUID]string // the root's: every captured node's canonical key, posts and documents included
}

// captureSpaceTree reads the one space under parent (a template's body, or with root a live source) and its subtree.
func captureSpaceTree(ctx context.Context, tx CreationTx, parent uuid.UUID, root *uuid.UUID) (*sourceNode, error) {
	bodies, err := tx.SpaceBodies(ctx, parent, root, true, true)
	if err != nil {
		return nil, err
	}
	children := make(map[uuid.UUID][]*sourceNode)
	for _, body := range bodies {
		children[body.Parent] = append(children[body.Parent], &sourceNode{SourceSpace: body})
	}
	if len(children[parent]) != 1 {
		return nil, ErrTemplateNotReady
	}
	top := children[parent][0]
	keys, err := tx.SourceKeys(ctx, top.ID)
	if err != nil {
		return nil, err
	}
	top.keys = keys
	for _, nodes := range children {
		for _, node := range nodes {
			if len(node.Body.Flow) == 0 || string(node.Body.Flow) == "null" {
				return nil, ErrTemplateNotReady
			}
			node.Key, node.Target, node.Children = keys[node.ID], uuid.Must(uuid.NewV7()), children[node.ID]
		}
	}
	owners := make([]uuid.UUID, 0, len(keys))
	for id := range keys {
		owners = append(owners, id)
	}
	top.References, err = tx.SourceReferences(ctx, owners) // F1's READ on each target, read here once
	return top, err
}

type spaceCopier struct {
	tx                         CreationTx
	documents                  *DocumentService
	author                     uuid.UUID
	origin                     *uuid.UUID // the template copied; nil for a capture, whose source is live
	admission                  SpaceAdmission
	public, topLevel, explicit bool
	strictRootDescription      bool
	result                     *CopyResult
	keys                       map[uuid.UUID]string
	copies                     map[uuid.UUID]uuid.UUID                 // source entity → its copy
	staged                     map[uuid.UUID]*preparedPostDocumentCopy // source document → its prepared copy
	unreadable                 map[uuid.UUID]bool                      // a capture's subspaces and posts without READ (B4)
	sources                    map[uuid.UUID]PostTemplateSource        // a capture's observed rows and post bodies (B5)
	plans                      func(context.Context) error             // a top-level create's plan assignment, once the root exists
}

func (c *spaceCopier) admitted(level int) bool {
	return c.admission.MaxDepth == nil || c.admission.Chain+level <= *c.admission.MaxDepth
}

// write copies one source space and its admitted children in source order; a child past max_depth is an omission,
// as is a capture's unreadable subspace. Documents copy from their prepared entries.
func (c *spaceCopier) write(ctx context.Context, node *sourceNode, parent uuid.UUID, handle *string, account *uuid.UUID, level int) error {
	ctx = fileref.AsCopy(ctx)
	entity := NewEntity{node.Target, parent, c.author, "space", handle, node.Body.Profile}
	// Every created space of a top-level create; a subspace's root only, when its creator is a parent member
	roles := c.public && (c.topLevel || level == 0 && c.admission.Member)
	var placed func(context.Context) error
	if level == 0 {
		placed = c.plans
	}
	body := node.Body
	if c.origin != nil {
		if err := body.preparePhaseSidebars(account == nil); err != nil {
			return err
		}
	}
	if _, err := writeSpaceBody(ctx, c.tx, entity, account, c.origin, body, roles, placed, c.copyPost); err != nil {
		return err
	}
	descriptionCtx := ctx
	if level == 0 && c.strictRootDescription {
		descriptionCtx = fileref.Strict(ctx)
	}
	if err := c.tx.SpaceCopy(descriptionCtx, node.Target, parent, node.Body.Profile.Description); err != nil {
		return err
	}
	if err := c.content(ctx, node.ID, node.Target, node.Body.Tags); err != nil {
		return err
	}
	return c.writeChildren(ctx, node, level+1)
}

func (c *spaceCopier) writeChildren(ctx context.Context, node *sourceNode, level int) error {
	for _, child := range node.Children {
		switch {
		case !c.admitted(level):
			c.result.Omissions = append(c.result.Omissions, Omission{Path: child.Key, Code: "DEPTH_EXCEEDED"})
		case c.unreadable[child.ID]:
			c.result.Omissions = append(c.result.Omissions, Omission{Path: child.Key, Code: "SUBSPACE_UNAVAILABLE"})
		default:
			if err := c.write(ctx, child, node.Target, nil, nil, level); err != nil {
				return err
			}
		}
	}
	return nil
}

// Each copied subspace phase keeps its sidebar or receives the generic default.
// The subspace page displays the first phase's list.
func (body *SpaceBody) preparePhaseSidebars(subspace bool) error {
	if !subspace {
		return nil
	}
	body.Stages = slices.Clone(body.Stages)
	var first json.RawMessage
	for i, stage := range body.Stages {
		var settings map[string]json.RawMessage
		if err := json.Unmarshal(stage.Settings, &settings); err != nil {
			return err
		}
		sidebar := settings["sidebar"]
		if sidebar == nil || string(sidebar) == "null" {
			sidebar = json.RawMessage(genericStageSidebar)
			if settings == nil {
				settings = make(map[string]json.RawMessage)
			}
			settings["sidebar"] = sidebar
			encoded, err := json.Marshal(settings)
			if err != nil {
				return err
			}
			body.Stages[i].Settings = encoded
		}
		if i == 0 {
			first = sidebar
		}
	}
	if first == nil {
		return nil
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(body.Settings, &settings); err != nil {
		return err
	}
	if settings == nil {
		settings = make(map[string]json.RawMessage)
	}
	settings["subspace_sidebar"] = first
	var err error
	body.Settings, err = json.Marshal(settings)
	return err
}

// visit calls fn on node and on every descendant write copies: admitted and readable.
func (c *spaceCopier) visit(node *sourceNode, level int, fn func(*sourceNode)) {
	fn(node)
	for _, child := range node.Children {
		if c.admitted(level+1) && !c.unreadable[child.ID] {
			c.visit(child, level+1, fn)
		}
	}
}

// posts lists the source posts write copies under root (B4: unreadable ones are left before any byte is read).
func (c *spaceCopier) posts(root *sourceNode) (posts []uuid.UUID) {
	c.visit(root, 0, func(node *sourceNode) {
		for _, post := range node.Body.Posts {
			if !c.unreadable[post.Source] {
				posts = append(posts, post.Source)
			}
		}
	})
	return posts
}

// content copies a source entity's tags, links and clone attributes, and records the copy for the reference pass.
func (c *spaceCopier) content(ctx context.Context, source, target uuid.UUID, tags []string) error {
	c.copies[source] = target
	if err := c.tx.Labels(ctx, target, tags); err != nil {
		return err
	}
	return c.tx.PostCreation().CopyTemplateRows(ctx, PostTemplateSource{ID: source, Rows: c.sources[source].Rows}, c.origin,
		NewEntity{ID: target, Author: c.author, Type: "space"})
}

// planReferences decides the copied entities' references on the capture: a local target
// is kept for its copy and one left uncopied refuses; an external target the actor may not READ, or of a type its role
// does not declare, is dropped as REFERENCE_UNAVAILABLE at its local path.
func (c *spaceCopier) planReferences(root *sourceNode) ([]SourceReference, error) {
	copied := map[uuid.UUID]bool{}
	c.visit(root, 0, func(node *sourceNode) {
		copied[node.ID] = true
		for _, post := range node.Body.Posts {
			copied[post.Source] = !c.unreadable[post.Source]
		}
	})
	kept := []SourceReference{}
	for _, r := range root.References {
		path := fmt.Sprintf("%s/references/%d", c.keys[r.Owner], r.Position)
		_, captured := c.keys[r.Target]
		switch {
		case !copied[r.Owner]:
		case captured && !copied[r.Target] && c.origin != nil:
			return nil, &ValidationError{Message: path + ": its local target is not copied", Cause: ErrValidation}
		case captured && !copied[r.Target], // a capture's target it cannot READ (B4)
			!captured && (!r.Readable || r.TargetTypes != nil && !slices.Contains(r.TargetTypes, r.TargetType)):
			c.result.Omissions = append(c.result.Omissions, Omission{Path: path, Code: "REFERENCE_UNAVAILABLE"})
		default:
			kept = append(kept, r)
		}
	}
	return kept, nil
}

// insertReferences writes the kept references once their owners and local targets have their copies.
func (c *spaceCopier) insertReferences(ctx context.Context, kept []SourceReference) error {
	references := make([]NewReference, len(kept))
	for i, r := range kept {
		target := r.Target
		if copied, local := c.copies[r.Target]; local {
			target = copied
		}
		references[i] = NewReference{Owner: c.copies[r.Owner], Target: target, Role: r.Role, SortOrder: r.SortOrder}
	}
	slices.SortStableFunc(c.result.Omissions, func(a, b Omission) int { return ordinal(a.Path) - ordinal(b.Path) }) // source order
	return c.tx.InsertReferences(ctx, references)
}

// ordinal is the source position of the node an omission path starts with (n<ordinal>[/...]).
func ordinal(path string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(strings.SplitN(path, "/", 2)[0], "n"))
	return n
}

func (c *spaceCopier) copyPost(ctx context.Context, space, stage uuid.UUID, post SpaceBodyPost) error {
	if c.unreadable[post.Source] {
		c.result.Omissions = append(c.result.Omissions, Omission{Path: c.keys[post.Source], Code: "POST_UNAVAILABLE"})
		return nil
	}
	source := c.sources[post.Source]
	if c.sources == nil { // a template's post, read in its copy's write; a capture's was observed
		var err error
		if source, err = c.tx.PostCreation().TemplateBody(ctx, c.origin, &post.Source, c.explicit); err != nil {
			return err
		}
	}
	source.documentCopies = c.staged
	id, err := CreateSpaceBodyPostInTx(ctx, c.tx, SpaceBodyPostInput{
		Parent: space, Stage: stage, Author: c.author, Body: post, Template: c.origin, Source: &source, Documents: c.documents,
	})
	if err != nil {
		return logging.Diagnostic("copying space body post").Annotate(err)
	}
	c.copies[post.Source] = id
	return nil
}

type spacePostCopy func(context.Context, uuid.UUID, uuid.UUID, SpaceBodyPost) error

// placed runs once the space row exists, before any post or document is copied: a top-level create assigns its plans
// there, so a copied Office document finds the space's entitlement.
func writeSpaceBody(ctx context.Context, tx CreationTx, root NewEntity, account, origin *uuid.UUID, body SpaceBody, roles bool,
	placed func(context.Context) error, copyPost spacePostCopy) (map[string]uuid.UUID, error) {
	if err := tx.Space(ctx, root, account, origin, body, roles); err != nil {
		return nil, err
	}
	if placed != nil {
		if err := placed(ctx); err != nil {
			return nil, err
		}
	}
	stages, err := tx.Choices(ctx, root.ID, root.Author, "stage", body.Flow, body.Stages)
	if err != nil {
		return nil, err
	}
	if body.CurrentStage != nil {
		stage, ok := stages[*body.CurrentStage]
		if !ok {
			return nil, logging.Diagnostic("current stage is outside the copied stage set").Wrap(domain.ErrInvalid)
		}
		if err := tx.SetCurrentStage(ctx, root.ID, stage); err != nil {
			return nil, err
		}
	}
	if origin != nil {
		if err := createContentRoom(ctx, tx, root.ID, root.Author, root.Profile.Name, "updates"); err != nil {
			return nil, err
		}
	}
	for _, post := range body.Posts {
		stage, ok := stages[post.Stage]
		if !ok {
			return nil, logging.Diagnostic("post stage is outside the copied stage set").Wrap(domain.ErrInvalid)
		}
		if copyPost != nil {
			if err := copyPost(ctx, root.ID, stage, post); err != nil {
				return nil, err
			}
		} else if _, err := CreateSpaceBodyPostInTx(ctx, tx, SpaceBodyPostInput{Parent: root.ID, Stage: stage, Author: root.Author, Body: post}); err != nil {
			return nil, err
		}
	}
	return stages, nil
}

func createContentRoom(ctx context.Context, tx CreationTx, parent, author uuid.UUID, name, kind string) error {
	id := uuid.Must(uuid.NewV7())
	return tx.Room(ctx, NewEntity{id, parent, author, "room", nil, CreationProfile{Name: name}}, kind)
}

// AssignRole grants a role; an actor becoming an organisation's admin or owner also administers its account, as legacy
// (S:domain/access/role-set/role.set.service.ts:831-846) and as the importer maps it (cmd/importer/actors/
// credential_import.go:33): CREATE_SPACE there.
func (s Creation) AssignRole(ctx context.Context, author, actor, resource uuid.UUID, role credential.Role) error {
	return s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		account, held, err := tx.OrganizationAccount(ctx, resource, actor)
		if err != nil {
			return err
		}
		administers := account != nil && !held && (role == "admin" || role == "owner")
		if err := tx.Grant(ctx, &credential.Credential{ActorID: actor, ResourceID: resource, Role: role, IssuedBy: &author}); err != nil || !administers {
			return err
		}
		return tx.Grant(ctx, &credential.Credential{ActorID: actor, ResourceID: *account, Role: "admin", IssuedBy: &author})
	})
}
