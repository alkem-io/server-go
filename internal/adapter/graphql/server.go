package graphql

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/99designs/gqlgen/graphql/handler"
	gqlext "github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/lru"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/graphql/extension"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

// NewServer assembles a gqlgen handler for one mount. The same executable
// schema serves both mounts; `public` swaps the extension set: the public
// mount is locked to the Configuration surface, and the private mount
// allows introspection.
func NewServer(es graphql.ExecutableSchema, devMode, public bool, queryRead ...func(context.Context, func(context.Context) error) error) http.Handler {
	srv := handler.New(es)
	for _, protocol := range []graphql.Transport{
		transport.Websocket{PingPongInterval: 25 * time.Second, InitFunc: admitSocket, Implementation: socketUpgrade{}},
		writtenOnce{}, transport.GET{},
	} {
		srv.AddTransport(diagnosticTransport{Transport: protocol, schema: es.Schema()})
	}
	srv.SetQueryCache(lru.New[*ast.QueryDocument](1000))
	srv.SetErrorPresenter(ErrorPresenter)
	srv.SetRecoverFunc(func(context.Context, any) error {
		return logging.RecoveredPanic("GraphQL resolver panicked")
	})
	if len(queryRead) != 0 {
		srv.AroundRootFields(func(ctx context.Context, next graphql.RootResolver) graphql.Marshaler {
			source, _ := ctx.Value(diagnosticSourceKey{}).(diagnosticTransport)
			if _, socket := source.Transport.(transport.Websocket); socket || graphql.GetOperationContext(ctx).Operation.Operation != ast.Query {
				return next(ctx)
			}
			ctx = context.WithValue(ctx, app.ViewerMemoKey{}, &app.ViewerMemo{})
			var result graphql.Marshaler
			err := queryRead[0](ctx, func(ctx context.Context) error {
				result = next(ctx)
				return nil
			})
			if err != nil {
				field := graphql.GetRootFieldContext(ctx).Field
				graphql.AddError(graphql.WithPathContext(ctx, graphql.NewPathWithField(field.Alias)), err)
				return graphql.Null
			}
			return result
		})
	}
	extensions := []graphql.HandlerExtension{extension.RequestContext{}}

	if public {
		extensions = append(extensions, extension.PublicOnly{})
	} else {
		extensions = append(extensions, gqlext.Introspection{})
	}
	if devMode {
		// response extension; the pgx tracer is a no-op without it.
		extensions = append(extensions, extension.SQLStats{})
	}
	return registerServer(srv, extensions)
}

type diagnosticSourceKey struct{}
type refusedDocumentKey struct{}

type diagnosticTransport struct {
	graphql.Transport
	schema *ast.Schema
}

func (t diagnosticTransport) Do(w http.ResponseWriter, r *http.Request, exec graphql.GraphExecutor) {
	ctx := context.WithValue(r.Context(), diagnosticSourceKey{}, t)
	var writer *graphqlErrorWriter
	if _, get := t.Transport.(transport.GET); get {
		writer, _ = w.(*graphqlErrorWriter)
	}
	t.Transport.Do(w, r.WithContext(ctx), diagnosticExecutor{GraphExecutor: exec, getWriter: writer})
}

type diagnosticExecutor struct {
	graphql.GraphExecutor
	getWriter *graphqlErrorWriter
}

func (e diagnosticExecutor) CreateOperationContext(ctx context.Context, params *graphql.RawParams) (*graphql.OperationContext, gqlerror.List) {
	op, errs := e.GraphExecutor.CreateOperationContext(ctx, params)
	if e.getWriter != nil && len(errs) == 0 && op.Operation.Operation != ast.Query {
		e.getWriter.request = e.getWriter.request.WithContext(graphql.WithOperationContext(ctx, op))
	}
	return op, errs
}

func (e diagnosticExecutor) DispatchOperation(ctx context.Context, op *graphql.OperationContext) (graphql.ResponseHandler, context.Context) {
	timing := logging.TimingFrom(ctx)
	if timing == nil {
		return e.GraphExecutor.DispatchOperation(ctx, op)
	}
	started := time.Now()
	responses, ctx := e.GraphExecutor.DispatchOperation(ctx, op)
	return func(ctx context.Context) *graphql.Response {
		response := responses(ctx)
		timing.Resolve(started)
		return response
	}, ctx
}

func (e diagnosticExecutor) DispatchError(ctx context.Context, list gqlerror.List) *graphql.Response {
	if graphql.HasOperationContext(ctx) && protocolCode(list[0]) == errcode.ValidationFailed {
		op := graphql.GetOperationContext(ctx)
		if op.Doc == nil && len(op.RawQuery) <= 32<<10 {
			// gqlgen discards the document on validation failure. Parse it once for the log.
			doc, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: op.RawQuery}, 4096)
			if err == nil {
				ctx = context.WithValue(ctx, refusedDocumentKey{}, doc)
			}
		}
	}
	return e.GraphExecutor.DispatchError(ctx, list)
}

func recordOperation(ctx context.Context, operation *graphql.OperationContext) {
	source, _ := ctx.Value(diagnosticSourceKey{}).(diagnosticTransport)
	_, socket := source.Transport.(transport.Websocket)
	if socket && operation.Operation.Operation != ast.Mutation {
		return
	}
	selection := graphql.CollectFields(operation, operation.Operation.SelectionSet, nil) //nolint:forbidigo // the operation's own root set lives for the request
	action := ""
	if len(selection) == 1 {
		action = selection[0].Name
	}
	var roots strings.Builder
	for i, field := range selection {
		if roots.Len()+len(field.Name)+1 > 512 {
			break
		}
		if i > 0 {
			roots.WriteByte(',')
		}
		roots.WriteString(field.Name)
	}
	fields := append(operationFields(operation.Operation), zap.String("operationFields", roots.String()))
	if socket {
		app.RequestLogger(ctx).Named("requests").Info("graphql mutation started",
			append(fields, zap.String("route", logging.Route(ctx)))...)
		return
	}
	logging.SetGraphQLOperation(ctx, action, fields)
}

type socketUpgrade struct{}

func (socketUpgrade) Accept(w http.ResponseWriter, r *http.Request, options transport.WebsocketAcceptOptions) (transport.WebsocketConn, error) {
	conn, err := (transport.CoderWebsocketImplementation{}).Accept(w, r, options)
	if err != nil {
		return nil, err
	}
	logging.WebSocketAccepted(r.Context())
	return socketErrorConn{WebsocketConn: conn, request: r}, nil
}

type socketErrorConn struct {
	transport.WebsocketConn
	request *http.Request
}

func (c socketErrorConn) SetReadLimit(limit int64) {
	if conn, ok := c.WebsocketConn.(transport.WebsocketReadLimiter); ok {
		conn.SetReadLimit(limit)
	}
}

func (c socketErrorConn) SetReadDeadline(deadline time.Time) error {
	if conn, ok := c.WebsocketConn.(transport.WebsocketReadDeadliner); ok {
		return conn.SetReadDeadline(deadline)
	}
	return nil
}

func (c socketErrorConn) WriteJSON(value any) error {
	kind, id, encoded, err := logging.GraphQLSocketErrorPayload(value)
	if err != nil {
		return err
	}
	if kind == "" {
		return c.WebsocketConn.WriteJSON(value)
	}
	var errs gqlerror.List
	var payload any
	switch kind {
	case "error":
		if err := json.Unmarshal(encoded, &errs); err != nil {
			return err
		}
		payload = errs
	case "connection_error":
		var failure gqlerror.Error
		if err := json.Unmarshal(encoded, &failure); err != nil {
			return err
		}
		errs = gqlerror.List{&failure}
		payload = &failure
	}
	if !referenceErrors(c.request.Context(), errs, "WS_PROTOCOL") {
		return c.WebsocketConn.WriteJSON(value)
	}
	return c.WebsocketConn.WriteJSON(struct {
		Payload any    `json:"payload"`
		ID      string `json:"id,omitempty"`
		Type    string `json:"type"`
	}{payload, id, kind})
}

// admitSocket admits signed-in sockets and ends each at its session's expiry. The upgrader rejects cross-host
// origins because the socket authenticates by cookie.
func admitSocket(ctx context.Context, _ transport.InitPayload) (context.Context, *transport.InitPayload, error) {
	if app.ActorFrom(ctx).Anonymous { // 4401 is fatal to graphql-ws: an anonymous client does not reconnect in a loop
		return transport.WithWebsocketCloseCode(ctx, 4401), nil, fmt.Errorf("subscriptions need a signed-in session: %w", domain.ErrForbidden)
	}
	if session, ok := app.SessionResolutionFrom(ctx); ok {
		var end context.CancelFunc
		ctx, end = context.WithDeadline(ctx, session.ExpiresAt)
		context.AfterFunc(ctx, end)
	}
	return context.WithValue(ctx, resolver.SocketBudgetKey{}, new(atomic.Int32)), nil, nil
}

func registerServer(srv *handler.Server, extensions []graphql.HandlerExtension) http.Handler {
	srv.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		responses := next(ctx)
		return func(ctx context.Context) *graphql.Response {
			response := responses(ctx)
			if response != nil && len(response.Errors) > 0 {
				referenceErrors(ctx, response.Errors, "INTERNAL")
			}
			return response
		}
	})
	plainScalars := true
	for _, ext := range extensions {
		switch ext.(type) {
		case gqlext.Introspection:
			// Only flips DisableIntrospection. Scalar field execution is unchanged.
		case graphql.FieldInterceptor, graphql.OperationContextMutator:
			plainScalars = false
		}
		srv.Use(ext)
	}
	srv.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		operation := graphql.GetOperationContext(ctx)
		recordOperation(ctx, operation)
		if err := resolver.PrepareSelections(ctx); err != nil {
			return graphql.OneShot(&graphql.Response{Errors: gqlerror.List{ErrorPresenter(ctx, err)}})
		}
		ctx = context.WithValue(ctx, generated.PlainScalarFieldsKey{}, plainScalars)
		ctx = context.WithValue(ctx, app.ViewerMemoKey{}, &app.ViewerMemo{})
		return next(context.WithValue(ctx, app.DocumentSaveHealthKey{}, &app.DocumentSaveHealth{}))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (transport.Websocket{}).Supports(r) {
			srv.ServeHTTP(w, r)
			return
		}
		writer := &graphqlErrorWriter{ResponseWriter: w, request: r}
		srv.ServeHTTP(writer, r)
		if writer.pending != 0 {
			w.WriteHeader(writer.pending)
		}
	})
}

// gqlgen writes a transport error's status before presenting and writing its JSON.
// Hold that status until the first error has supplied the header's reference.
type graphqlErrorWriter struct {
	http.ResponseWriter
	request *http.Request
	pending int
}

func (w *graphqlErrorWriter) WriteHeader(status int) {
	if w.pending == 0 {
		w.pending = status
	}
}

func (w *graphqlErrorWriter) Write(body []byte) (int, error) {
	if timing := logging.TimingFrom(w.request.Context()); timing != nil {
		timing.Envelope()
	}
	if w.pending == 0 {
		return w.ResponseWriter.Write(body)
	}
	size := len(body)
	if w.pending >= 400 && w.Header().Get(logging.ErrorHeader) == "" {
		body = referenceTransportErrors(w.request.Context(), w.pending, body)
	}
	w.ResponseWriter.WriteHeader(w.pending)
	w.pending = 0
	if _, err := w.ResponseWriter.Write(body); err != nil {
		return 0, err
	}
	return size, nil
}

// Some HTTP transport errors bypass gqlgen's presenter. Preserve their wire messages.
func referenceTransportErrors(ctx context.Context, status int, body []byte) []byte {
	var response graphql.Response
	if json.Unmarshal(body, &response) != nil || !referenceErrors(ctx, response.Errors, "HTTP_"+strconv.Itoa(status)) {
		return body
	}
	if encoded, err := json.Marshal(response); err == nil {
		return encoded
	}
	return body
}

func referenceErrors(ctx context.Context, errs gqlerror.List, fallbackCode string) bool {
	added := false
	for _, err := range errs {
		if err.Extensions["errorId"] != nil {
			continue
		}
		code, _ := err.Extensions["code"].(string)
		if code == "" {
			code = fallbackCode
		}
		if err.Extensions == nil {
			err.Extensions = make(map[string]any, 1)
		}
		err.Extensions["errorId"] = logRefusal(ctx, err, code)
		added = true
	}
	if len(errs) != 0 {
		if id, ok := errs[0].Extensions["errorId"].(uuid.UUID); ok {
			logging.GraphQLResponse(ctx, id)
		}
	}
	return added
}
