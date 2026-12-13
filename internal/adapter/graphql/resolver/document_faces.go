package resolver

import (
	"context"
	"slices"
	"strings"

	"github.com/99designs/gqlgen/graphql"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func bootDocument(n *app.NodeHeader, headers app.BootDocument) (*model.Document, error) {
	result := &model.Document{ID: n.ID, EntityType: n.Type, Can: &model.DocumentCan{Privileges: n.Privileges}}
	if n.Has("READ") && n.Handle != nil && *n.Handle != "" {
		result.URL = bootURL(n, headers)
	}
	face := n.Document
	if n.HeaderOnly || face == nil { // no face field selected: the header answers id, url and can.read
		result.Can.Read = n.Has("READ")
		return result, nil
	}
	result.Face = face
	result.CreatedBy = postActor(headers, face.CreatedBy)
	if s := face.PreviewSettings; s != nil {
		result.PreviewSettings = &model.PreviewSettings{Mode: model.PreviewMode(strings.ToUpper(s.Mode)), Coordinates: (*model.PreviewCoordinates)(s.Coordinates)}
	}
	has := func(field string) bool { return slices.Contains(face.Privileges, app.DocumentCanPrivilege(field)) }
	result.Can = &model.DocumentCan{Privileges: face.Privileges, Read: has("read"), Edit: has("edit") && face.Writable,
		Rename: has("rename"), Delete: has("delete"), Share: has("share"), Sign: has("sign") && face.SigningEntitled}
	result.UpdatedAt, result.ContentVersion, result.Engine = face.UpdatedAt, int(face.ContentVersion), face.Engine
	result.DocType, result.Role = model.DocType(strings.ToUpper(face.DocType)), model.DocRole(strings.ToUpper(face.Role))
	result.UpdatePolicy, result.DraftExpiresAt = model.UpdatePolicy(strings.ToUpper(face.UpdatePolicy)), face.DraftExpiresAt
	result.ContentFile, result.Preview = documentFile(face.ContentFile), documentFile(face.Preview)
	if face.Attestations != nil {
		result.Attestations = make([]model.Attestation, len(face.Attestations))
		for i, a := range face.Attestations {
			result.Attestations[i] = *attestation(a)
			result.Attestations[i].Subject, result.Attestations[i].Issuer = result, postActor(headers, a.Issuer)
			if file := result.Attestations[i].PayloadFile; file != nil { // the payload occurrence names the copy
				file.URL += "?owner=" + n.ID.String() + "&slot=payload"
			}
		}
	}
	if face.Role == "standalone" && n.DisplayName != nil {
		result.About = bootAbout(n)
	}
	return result, nil
}

func (r *Resolver) Document() generated.DocumentResolver { return &documentResolver{r} }

type documentResolver struct{ *Resolver }

func (*documentResolver) Versions(_ context.Context, obj *model.Document, last *int) ([]model.FileRef, error) {
	count := 20
	if last != nil {
		count = *last
	}
	if count <= 0 {
		return nil, domain.ErrInvalid
	}
	// bootDocument and the documentField directive admit Versions only with a readable face.
	files := obj.Face.Versions[:min(count, len(obj.Face.Versions))]
	result := make([]model.FileRef, len(files))
	for i := range files {
		result[i].File = documentFile(&files[i])
		result[i].Alt = files[i].Alt
	}
	return result, nil
}

func documentFile(file *app.DocumentFileFace) *model.File {
	if file == nil {
		return nil
	}
	return &model.File{ID: file.ID, URL: "/api/files/" + file.ID.String(), Mime: file.MIME, Size: file.Size}
}

func documentField(ctx context.Context, obj any, next graphql.Resolver) (any, error) {
	document, ok := obj.(*model.Document)
	if !ok || document == nil || document.Can == nil || !document.Can.Read {
		return nil, domain.ErrForbidden
	}
	return next(ctx)
}
