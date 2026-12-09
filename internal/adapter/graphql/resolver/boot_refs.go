package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *Resolver) Template() generated.TemplateResolver { return &templateResolver{r} }

type templateResolver struct{ *Resolver }

func (r *templateResolver) Scope(_ context.Context, obj *model.Template) (model.Node, error) {
	return faceNode(obj.Document, obj.ScopeID)
}

// faceNode serves a node-valued field under the one disclosure rule: a header with neither READ nor READ_META is the
// answer for an id that does not exist, and READ_META alone serves the face card (the fields beyond the face are gated
// per field).
func faceNode(document app.BootDocument, id uuid.UUID) (model.Node, error) {
	header := document[id]
	if header == nil || !header.FaceVisible() {
		return nil, domain.ErrNotFound
	}
	return bootNode(header, document)
}

func (*templateResolver) Can(ctx context.Context, obj *model.Template) (*model.TemplateCan, error) {
	header := obj.Document[obj.ID]
	if !header.Has("READ") {
		return nil, domain.ErrForbidden
	}
	verdicts := header.Details.ReadFieldVerdicts
	for _, field := range graphql.CollectFieldsCtx(ctx, nil) {
		if field.Name == "privileges" || field.Name == "__typename" {
			continue
		}
		if _, declared := verdicts["can."+field.Name]; !declared {
			return nil, domain.ErrUnavailable
		}
	}
	var privileges []string
	if header.Template != nil {
		privileges = header.Template.Privileges
	}
	return &model.TemplateCan{
		Privileges: orEmpty(privileges), Read: verdicts["can.read"], Update: verdicts["can.update"],
		Delete: verdicts["can.delete"], Use: verdicts["can.use"],
	}, nil
}

func (r *Resolver) InnovationPack() generated.InnovationPackResolver {
	return &innovationPackResolver{r}
}

type innovationPackResolver struct{ *Resolver }

// Can answers the pack's declared can rules (013 F013, F029).
func (*innovationPackResolver) Can(ctx context.Context, obj *model.InnovationPack) (*model.CatalogCan, error) {
	return catalogueCan(ctx, obj.Header)
}

func (r *Resolver) InnovationHub() generated.InnovationHubResolver {
	return &innovationHubResolver{r}
}

type innovationHubResolver struct{ *Resolver }

func (*innovationHubResolver) Curated(_ context.Context, obj *model.InnovationHub) ([]model.CuratedItem, error) {
	return curatedItems(obj.Header, obj.Document)
}

// Can answers the hub's declared can rules, as the pack's (013 F013).
func (*innovationHubResolver) Can(ctx context.Context, obj *model.InnovationHub) (*model.CatalogCan, error) {
	return catalogueCan(ctx, obj.Header)
}

// catalogueCan answers each selected capability by its declared can rule, the verdict of its one privilege (update UPDATE,
// delete DELETE, on the item); a capability without a declared rule is unavailable, never false.
func catalogueCan(ctx context.Context, header *app.NodeHeader) (*model.CatalogCan, error) {
	can := map[string]bool{}
	for _, field := range graphql.CollectFieldsCtx(ctx, nil) {
		allowed, known := header.Details.ReadFieldVerdicts["can."+field.Name]
		if !known && field.Name != "__typename" {
			return nil, domain.ErrUnavailable
		}
		can[field.Name] = allowed
	}
	return &model.CatalogCan{Update: can["update"], Delete: can["delete"]}, nil
}

func templateDocument(header *app.NodeHeader, headers app.BootDocument) (*model.Document, error) {
	if header.Document == nil {
		return &model.Document{ID: header.ID, EntityType: header.Type}, nil
	}
	return bootDocument(header, headers)
}

func (r *Resolver) Stage() generated.StageResolver { return &stageResolver{r} }

type stageResolver struct{ *Resolver }

func (*stageResolver) DefaultTemplate(_ context.Context, obj *model.Stage) (*model.Template, error) {
	if obj.DefaultTemplateID == uuid.Nil {
		return obj.DefaultTemplate, nil
	}
	if header := obj.Document[obj.DefaultTemplateID]; header.Has("READ") {
		return bootTemplate(header, obj.Document)
	}
	return nil, nil
}
