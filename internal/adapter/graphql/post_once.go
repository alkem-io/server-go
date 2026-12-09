package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler/transport"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
)

// writtenOnce is gqlgen's POST transport whose operation response is written once: the envelope json.Marshal would write
// around the executor's already-encoded data, which json.Marshal would otherwise validate and copy again (gqlgen v0.17.91
// transport/util.go:13-19). Every other response (request and operation errors) stays POST's own.
type writtenOnce struct{ transport.POST }

var postResponseBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func releasePostResponseBuffer(buf *bytes.Buffer) {
	// Keep room for a full page while letting unusually large responses be collected.
	if buf.Cap() <= 1<<20 {
		buf.Reset()
		postResponseBuffers.Put(buf)
	}
}

func (h writtenOnce) Do(w http.ResponseWriter, r *http.Request, exec graphql.GraphExecutor) {
	once := &onceWriter{ResponseWriter: w}
	buf := postResponseBuffers.Get().(*bytes.Buffer)
	// POST can still consume response.Data when writing the envelope falls back to gqlgen.
	defer releasePostResponseBuffer(buf)
	h.POST.Do(once, r, onceExecutor{GraphExecutor: exec, w: once, buf: buf})
}

type onceWriter struct {
	http.ResponseWriter
	written bool
}

// Write drops POST's own write of the placeholder after the response was written once.
func (w *onceWriter) Write(b []byte) (int, error) {
	if w.written {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

type onceExecutor struct {
	graphql.GraphExecutor
	w   *onceWriter
	buf *bytes.Buffer
}

func (e onceExecutor) DispatchOperation(ctx context.Context, rc *graphql.OperationContext) (graphql.ResponseHandler, context.Context) {
	responses, ctx := e.GraphExecutor.DispatchOperation(ctx, rc)
	return func(ctx context.Context) *graphql.Response {
		reserved := e.buf
		response := responses(context.WithValue(ctx, generated.ResponseBufferKey{}, reserved))
		if response == nil {
			return nil // gqlgen stops producing responses when the request is cancelled.
		}
		head, tail, err := envelope(response)
		if err != nil {
			return response
		}
		data, encoded := response.Data, reserved.Bytes()
		reusable := len(data) > 0 && len(encoded) == len(head)+len(data) &&
			&encoded[len(head)] == &data[0] && bytes.Equal(encoded[:len(head)], head) &&
			!bytes.ContainsAny(data, "<>&") && !bytes.Contains(data, []byte("\u2028")) && !bytes.Contains(data, []byte("\u2029"))
		body := reserved
		if !reusable {
			body = postResponseBuffers.Get().(*bytes.Buffer)
			defer releasePostResponseBuffer(body)
			body.Grow(len(head) + len(data) + len(tail) + 64)
			body.Write(head)
			if data == nil {
				body.WriteString("null")
			} else {
				json.HTMLEscape(body, data) // match json.Marshal's RawMessage escaping
			}
		}
		body.Write(tail)
		e.w.written = true
		_, _ = e.w.ResponseWriter.Write(body.Bytes())
		return &graphql.Response{}
	}, ctx
}

// envelope is what json.Marshal writes around the data of a graphql.Response, in its field order.
func envelope(r *graphql.Response) (head, tail []byte, err error) {
	head = []byte(`{`)
	if len(r.Errors) > 0 {
		errs, err := json.Marshal(r.Errors)
		if err != nil {
			return nil, nil, err
		}
		head = append(append(append(head, `"errors":`...), errs...), ',')
	}
	rest, err := json.Marshal(graphql.Response{Label: r.Label, Path: r.Path, HasNext: r.HasNext, Extensions: r.Extensions})
	if err != nil {
		return nil, nil, err
	}
	rest = bytes.TrimPrefix(rest, []byte(`{"data":null`)) // the remaining omitempty fields, then the closing brace
	return append(head, `"data":`...), rest, nil
}
