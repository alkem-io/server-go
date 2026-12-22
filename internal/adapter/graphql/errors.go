// Package graphql assembles the gqlgen handler: error presenter and server
// construction shared by both mounts.
package graphql

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/logging"
)

// ErrorPresenter exposes only classified client text; diagnostics stay in the request log.
func ErrorPresenter(ctx context.Context, err error) *gqlerror.Error {
	gqlErr := graphql.DefaultErrorPresenter(ctx, err)
	var code, message string
	switch {
	case errors.Is(err, app.ErrDelegationUnsupported):
		code, message = "DELEGATION_UNSUPPORTED", app.ErrDelegationUnsupported.Error()
	case errors.Is(err, domain.ErrEntitlement):
		code, message = "ENTITLEMENT", domain.ErrEntitlement.Error()
	case errors.Is(err, app.ErrTemplateNotReady):
		code, message = "TEMPLATE_NOT_READY", app.ErrTemplateNotReady.Error()
	case errors.Is(err, app.ErrDocumentActionUnavailable):
		code, message = "DOCUMENT_ACTION_UNAVAILABLE", app.ErrDocumentActionUnavailable.Error()
	case errors.Is(err, app.ErrUnsupportedDocumentSession):
		code, message = "UNSUPPORTED_DOCUMENT_SESSION", app.ErrUnsupportedDocumentSession.Error()
	case errors.Is(err, app.ErrVisitBudget):
		code, message = "VISIT_BUDGET_EXHAUSTED", "subtree visit budget exhausted"
	case errors.Is(err, app.ErrUnsupportedNodeType):
		code, message = "UNSUPPORTED_NODE_TYPE", app.ErrUnsupportedNodeType.Error()
	case errors.Is(err, domain.ErrNotFound):
		code, message = "NOT_FOUND", domain.ErrNotFound.Error()
	case errors.Is(err, domain.ErrForbidden):
		code, message = "FORBIDDEN", domain.ErrForbidden.Error()
	case errors.Is(err, app.ErrEmailChangeNoChange):
		code, message = "EMAIL_CHANGE_NO_CHANGE", app.ErrEmailChangeNoChange.Error()
	case errors.Is(err, domain.ErrConflict):
		code, message = "CONFLICT", domain.ErrConflict.Error()
	case errors.Is(err, app.ErrFileQuota):
		code, message = "VALIDATION", "QUOTA_EXCEEDED"
	case errors.Is(err, app.ErrFormAnswerRequired):
		code, message = "FORM_ANSWER_REQUIRED", app.ErrFormAnswerRequired.Error()
	default:
		code, message = fallbackError(err, gqlErr)
	}
	gqlErr = &gqlerror.Error{Message: message, Path: gqlErr.Path, Locations: gqlErr.Locations,
		Extensions: map[string]any{"code": code}}
	code = presentTypedError(err, gqlErr, code)
	gqlErr.Extensions["errorId"] = logRefusal(ctx, err, code)
	return gqlErr
}

func fallbackError(err error, gqlErr *gqlerror.Error) (code, message string) {
	switch {
	case errors.Is(err, app.ErrValidation), errors.Is(err, domain.ErrInvalid),
		errcode.GetErrorKind(gqlerror.List{gqlErr}) == errcode.KindProtocol:
		return "VALIDATION", domain.ErrInvalid.Error()
	case errors.Is(err, domain.ErrUnavailable):
		return "UNAVAILABLE", domain.ErrUnavailable.Error()
	default:
		return "INTERNAL", "internal error"
	}
}

// Field contexts provide schema names even when the response path uses aliases.
func errorFieldPath(ctx context.Context) string {
	var path ast.Path
	for field := graphql.GetFieldContext(ctx); field != nil; field = field.Parent {
		switch {
		case field.Index != nil:
			path = append(path, ast.PathIndex(*field.Index))
		case field.Field.Field != nil:
			path = append(path, ast.PathName(field.Field.Name))
		}
	}
	if len(path) == 0 {
		if root := graphql.GetRootFieldContext(ctx); root != nil && root.Field.Field != nil {
			return root.Field.Name
		}
	}
	slices.Reverse(path)
	return path.String()
}

func logRefusal(ctx context.Context, err error, code string) uuid.UUID {
	if errors.Is(err, context.Canceled) {
		code = "CANCELED"
	}
	errorID := logging.GraphQLError(ctx, code, errorFieldPath(ctx))
	logger := app.RequestLogger(ctx).Named("nest-filter")
	actor := app.ActorFrom(ctx)
	fields := append(diagnosticFields(ctx, err, code),
		zap.String("code", code), zap.Stringer("errorId", errorID), logging.ErrorDetails(err),
		zap.Stringer("actorId", actor.Effective), zap.Stringer("requesterID", actor.Requester),
	)
	if cause, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); ok {
		fields = append(fields, zap.String("sqlstate", cause.SQLState()))
	}
	var removed *app.RemovedReadPathError
	if errors.As(err, &removed) {
		logger.Error("placeholder hit", append(fields, zap.String("marker", "placeholder"), zap.String("site", removed.Site))...)
	} else {
		logger.Error("graphql request failed", fields...)
	}
	return errorID
}

func presentTypedError(err error, gqlErr *gqlerror.Error, code string) string {
	if errors.Is(err, app.ErrDuplicatePollOption) {
		gqlErr.Message, gqlErr.Extensions["code"] = app.ErrDuplicatePollOption.Error(), "DUPLICATE_POLL_OPTION"
		return "DUPLICATE_POLL_OPTION"
	}
	if errors.Is(err, app.ErrSpaceHandleTaken) {
		gqlErr.Message, gqlErr.Extensions["code"] = "handle is taken", "HANDLE_TAKEN"
		return "HANDLE_TAKEN"
	}
	if errors.Is(err, app.ErrOfficeDocumentsNotAllowed) {
		gqlErr.Message, gqlErr.Extensions["code"] = app.ErrOfficeDocumentsNotAllowed.Error(), "OFFICE_DOCUMENTS_NOT_ALLOWED"
		return "OFFICE_DOCUMENTS_NOT_ALLOWED"
	}
	if errors.Is(err, app.ErrPostTransferIneligible) {
		gqlErr.Message, gqlErr.Extensions["code"] = app.ErrPostTransferIneligible.Error(), "VALIDATION"
		gqlErr.Extensions["details"] = map[string]string{"code": "POST_TRANSFER_NOT_ALLOWED"}
		return "VALIDATION"
	}
	if errors.Is(err, app.ErrPostFormTransfer) {
		gqlErr.Message, gqlErr.Extensions["code"] = app.ErrPostFormTransfer.Error(), "VALIDATION"
		gqlErr.Extensions["details"] = map[string]string{"code": "FORM_TRANSFER_NOT_ALLOWED"}
		return "VALIDATION"
	}
	if errors.Is(err, app.ErrFormTransferNotAllowed) {
		gqlErr.Message, gqlErr.Extensions["code"] = app.ErrFormTransferNotAllowed.Error(), "VALIDATION"
		gqlErr.Extensions["details"] = map[string]string{"code": "FORM_TRANSFER_NOT_ALLOWED"}
		return "VALIDATION"
	}
	var unavailable *app.TemplateDefaultUnavailable
	if errors.As(err, &unavailable) {
		gqlErr.Message = "default unavailable"
		gqlErr.Extensions["code"], gqlErr.Extensions["slot"] = "DEFAULT_UNAVAILABLE", unavailable.Slot
		return "DEFAULT_UNAVAILABLE"
	}
	var budget *app.MessageBudgetRefusal
	if errors.As(err, &budget) {
		gqlErr.Message, gqlErr.Extensions["code"] = budget.Message, budget.Code
		return budget.Code
	}
	var parking *app.ParkingRefusal
	if errors.As(err, &parking) {
		gqlErr.Message, gqlErr.Extensions["code"] = parking.Message, parking.Code
		return parking.Code
	}
	var roleLimit *app.OrganizationRoleLimitError
	if errors.As(err, &roleLimit) {
		code := "ORGANIZATION_OWNER_LIMIT_REACHED"
		switch {
		case roleLimit.Minimum:
			code = "ORGANIZATION_OWNER_REQUIRED"
		case roleLimit.Role == "admin":
			code = "ORGANIZATION_ADMIN_LIMIT_REACHED"
		}
		gqlErr.Message, gqlErr.Extensions["code"] = roleLimit.Error(), code
		gqlErr.Extensions["role"], gqlErr.Extensions["limit"] = roleLimit.Role, roleLimit.Limit
		return code
	}
	if code == "VALIDATION" {
		return presentValidationError(err, gqlErr)
	}
	return code
}

func presentValidationError(err error, gqlErr *gqlerror.Error) string {
	if refusal, ok := errors.AsType[app.PDFSigningRefusal](err); ok {
		gqlErr.Message = refusal.Error()
		if refusal == app.PDFCosigningNotAvailable {
			gqlErr.Extensions["code"] = string(refusal)
			return string(refusal)
		}
		gqlErr.Extensions["details"] = map[string]string{"code": string(refusal)}
		return "VALIDATION"
	}
	var reference *fileref.UnavailableReference
	if errors.As(err, &reference) {
		gqlErr.Message = reference.Error()
		return "VALIDATION"
	}
	var validation *app.ValidationError
	if gqlErr.Message == domain.ErrInvalid.Error() && errors.As(err, &validation) {
		gqlErr.Message = validation.Message
	}
	return "VALIDATION"
}

func operationFields(op *ast.OperationDefinition) []zap.Field {
	return []zap.Field{zap.String("operationName", op.Name), zap.String("operationType", string(op.Operation))}
}

func protocolCode(err *gqlerror.Error) string {
	code, _ := err.Extensions["code"].(string)
	return code
}

func diagnosticFields(ctx context.Context, err error, code string) []zap.Field {
	fields := []zap.Field{zap.String("route", logging.Route(ctx)), zap.String("method", logging.Method(ctx))}
	var protocol string
	if gqlErr, ok := errors.AsType[*gqlerror.Error](err); ok {
		protocol = protocolCode(gqlErr)
		if len(gqlErr.Locations) > 0 {
			position := gqlErr.Locations[0]
			fields = append(fields, zap.Int("line", position.Line), zap.Int("column", position.Column))
		}
		fields = append(fields, zap.String("validationRule", gqlErr.Rule))
		if reason := transportReason(gqlErr, code); reason != "" {
			fields = append(fields, zap.String("reason", reason))
		}
	}
	if !graphql.HasOperationContext(ctx) {
		return append(fields, zap.String("phase", "transport"))
	}
	opCtx := graphql.GetOperationContext(ctx)
	phase := "execution"
	switch {
	case protocol == errcode.ParseFailed:
		phase = "parse"
	case protocol == errcode.ValidationFailed:
		phase = "validation"
	case strings.HasPrefix(code, "HTTP_"):
		phase = "transport"
	}
	fields = append(fields, zap.String("phase", phase))
	op, doc := opCtx.Operation, opCtx.Doc
	if refused, ok := ctx.Value(refusedDocumentKey{}).(*ast.QueryDocument); ok {
		doc, op = refused, refused.Operations.ForName(opCtx.OperationName)
	}
	if op == nil {
		return fields
	}
	fields = append(fields, operationFields(op)...)
	if field := graphql.GetFieldContext(ctx); field != nil && field.Field.Field != nil {
		fields = append(fields, zap.String("resolverField", field.Object+"."+field.Field.Name))
	}
	if source, ok := ctx.Value(diagnosticSourceKey{}).(diagnosticTransport); ok {
		fields = append(fields, queryOutline(source.schema, doc, op)...)
	}
	return fields
}

// These are gqlgen's transport messages. Keep the classification, never the message or its arguments.
func transportReason(err *gqlerror.Error, code string) string {
	switch {
	case strings.HasPrefix(err.Message, "json request body could not be decoded:"):
		return "request_json_invalid"
	case strings.HasPrefix(err.Message, "could not read request body:"):
		return "request_body_unreadable"
	case err.Message == "variables could not be decoded":
		return "variables_json_invalid"
	case err.Message == "extensions could not be decoded":
		return "extensions_json_invalid"
	case err.Message == "transport not supported":
		return "unsupported_transport"
	case code == "HTTP_406":
		return "get_requires_query"
	default:
		return ""
	}
}

func queryOutline(schema *ast.Schema, doc *ast.QueryDocument, op *ast.OperationDefinition) []zap.Field {
	root := schema.Query
	switch op.Operation {
	case ast.Mutation:
		root = schema.Mutation
	case ast.Subscription:
		root = schema.Subscription
	}
	var shape strings.Builder
	for _, variable := range op.VariableDefinitions {
		if name := variable.Type.Name(); schema.Types[name] == nil {
			if !writeQueryName(&shape, "type "+name) {
				break
			}
			shape.WriteByte(' ')
		}
	}
	var roots []string
	writeQueryShape(&shape, &roots, schema, doc, root, op.SelectionSet, 0, true)
	return []zap.Field{zap.String("operationFields", strings.Join(roots, ",")), zap.String("queryShape", shape.String())}
}

// Render only field names and unknown type names, including on refused queries.
// Never render aliases, arguments, values, directives or fragment labels.
func writeQueryShape(out *strings.Builder, roots *[]string, schema *ast.Schema, doc *ast.QueryDocument, parent *ast.Definition, selections ast.SelectionSet, depth int, root bool) {
	if parent == nil || len(selections) == 0 || depth == 4 || out.Len() >= 480 {
		return
	}
	out.WriteByte('{')
	for _, selection := range selections {
		if out.Len() >= 480 {
			break
		}
		switch field := selection.(type) {
		case *ast.Field:
			def := parent.Fields.ForName(field.Name)
			if writeQueryName(out, field.Name) && def != nil {
				if root {
					*roots = append(*roots, def.Name)
				}
				writeQueryShape(out, roots, schema, doc, schema.Types[def.Type.Name()], field.SelectionSet, depth+1, false)
			}
			out.WriteByte(' ')
		case *ast.InlineFragment:
			writeQueryFragmentShape(out, roots, schema, doc, parent, field.TypeCondition, field.SelectionSet, depth, root)
		case *ast.FragmentSpread:
			if fragment := doc.Fragments.ForName(field.Name); fragment != nil {
				writeQueryFragmentShape(out, roots, schema, doc, parent, fragment.TypeCondition, fragment.SelectionSet, depth, root)
			}
		}
	}
	out.WriteByte('}')
}

// GraphQL names are ASCII identifier tokens. The existing shape budget also
// bounds names that are not declared in the schema.
func writeQueryName(out *strings.Builder, name string) bool {
	if out.Len()+len(name) >= 480 {
		out.WriteByte('?')
		return false
	}
	out.WriteString(name)
	return true
}

func writeQueryFragmentShape(out *strings.Builder, roots *[]string, schema *ast.Schema, doc *ast.QueryDocument, parent *ast.Definition, condition string, selections ast.SelectionSet, depth int, root bool) {
	if condition != "" {
		parent = schema.Types[condition]
		if parent == nil {
			writeQueryName(out, "... on "+condition)
			out.WriteByte(' ')
			return
		}
	}
	writeQueryShape(out, roots, schema, doc, parent, selections, depth+1, root)
}
