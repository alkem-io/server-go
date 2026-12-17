package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

type fixedExecutor struct {
	response *graphql.Response
	reserve  bool
}

func (e fixedExecutor) CreateOperationContext(context.Context, *graphql.RawParams) (*graphql.OperationContext, gqlerror.List) {
	return &graphql.OperationContext{}, nil
}

func (e fixedExecutor) DispatchOperation(ctx context.Context, _ *graphql.OperationContext) (graphql.ResponseHandler, context.Context) {
	return func(ctx context.Context) *graphql.Response {
		if e.response == nil || !e.reserve || e.response.Data == nil {
			return e.response
		}
		buf := ctx.Value(generated.ResponseBufferKey{}).(*bytes.Buffer)
		buf.WriteString(`{"data":`)
		start := buf.Len()
		buf.Write(e.response.Data)
		response := *e.response
		response.Data = buf.Bytes()[start:]
		return &response
	}, ctx
}

func (e fixedExecutor) DispatchError(context.Context, gqlerror.List) *graphql.Response {
	return &graphql.Response{}
}

// The written-once response is the bytes json.Marshal writes for the same graphql.Response (gqlgen POST's writeJson),
// HTML escaping included; a JSON scalar adds no newline of its own.
func TestWrittenOnceIsWhatJSONMarshalWrites(t *testing.T) {
	t.Parallel()
	yes := true
	for name, response := range map[string]*graphql.Response{
		"plain data":          {Data: json.RawMessage(`{"a":[1,2,3]}`)},
		"data":                {Data: json.RawMessage(`{"a":"<b>&c","d":"  ","e":[1,{"f":null}]}`)},
		"null data":           {},
		"cancelled":           nil,
		"errors and data":     {Errors: gqlerror.List{{Message: `a "quoted" <error>`, Extensions: map[string]any{"code": "VALIDATION"}}}, Data: json.RawMessage(`{"g":1}`)},
		"extensions and rest": {Data: json.RawMessage(`{}`), Label: "l", HasNext: &yes, Extensions: map[string]any{"sql": 3}},
	} {
		t.Run(name, func(t *testing.T) {
			want, err := json.Marshal(response)
			require.NoError(t, err)
			for _, reserve := range []bool{false, true} {
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"query":"{ a }"}`)))
				request.Header.Set("Content-Type", "application/json")
				writtenOnce{}.Do(recorder, request, fixedExecutor{response: response, reserve: reserve})
				require.Equal(t, string(want), recorder.Body.String(), "reserved buffer: %t", reserve)
				require.Equal(t, http.StatusOK, recorder.Code)
			}
		})
	}
	var scalar bytes.Buffer
	model.MarshalJSON(map[string]any{"h": "<i>"}).MarshalGQL(&scalar)
	want, err := json.Marshal(map[string]any{"h": "<i>"})
	require.NoError(t, err)
	require.Equal(t, string(want), scalar.String(), "compact, HTML-escaped, no trailing newline")
}

func TestWrittenOnceAlternatesLargeAndSmallBodies(t *testing.T) {
	t.Parallel()
	large := json.RawMessage(`{"text":"` + strings.Repeat("x", 466900) + `"}`)
	for _, data := range []json.RawMessage{large, json.RawMessage(`{"text":"<small>&"}`), large, json.RawMessage(`{}`)} {
		response := &graphql.Response{Data: data}
		want, err := json.Marshal(response)
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"query":"{ a }"}`))
		request.Header.Set("Content-Type", "application/json")
		writtenOnce{}.Do(recorder, request, fixedExecutor{response: response, reserve: true})
		require.Equal(t, want, recorder.Body.Bytes())
	}
}
