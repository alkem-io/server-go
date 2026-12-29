// gqlgen runs the pinned generator with its scalar field templates extended.
package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed plain_fields.gotpl
var plainFields string

const responseBuffer = `{{ reserveImport "github.com/alkem-io/server-go/internal/logging" }}
type ResponseBufferKey struct{}

func marshalResponseData(ctx context.Context, data graphql.Marshaler) []byte {
	var local bytes.Buffer
	buf, start := &local, 0
	if reserved, _ := ctx.Value(ResponseBufferKey{}).(*bytes.Buffer); reserved != nil && reserved.Len() == 0 {
		buf = reserved
		buf.WriteString("{\"data\":")
		start = buf.Len()
	}
	if timing := logging.TimingFrom(ctx); timing != nil {
		started := time.Now()
		data.MarshalGQL(buf)
		timing.Payload(started)
	} else {
		data.MarshalGQL(buf)
	}
	encoded := buf.Bytes()
	return encoded[start:len(encoded):len(encoded)]
}

// deferredGroup is an object's @defer group, built only when one of its fields is deferred: only those fields
// touch it, and building it walks the path and allocates once for every object of a list.
func deferredGroup(ctx context.Context, fields []graphql.CollectedField) graphql.DeferredGroup {
	for _, field := range fields {
		if field.IsDeferred() {
			return graphql.NewDeferredGroup(ctx)
		}
	}
	return graphql.DeferredGroup{}
}

`

func main() {
	const module = "github.com/99designs/gqlgen"
	scratch, err := os.MkdirTemp("", "gqlgen-")
	check := func(err error) {
		if err != nil {
			_ = os.RemoveAll(scratch)
			log.Fatal(err)
		}
	}
	check(err)
	defer func() { _ = os.RemoveAll(scratch) }()

	download, err := exec.Command("go", "mod", "download", "-json", module).Output()
	check(err)
	var pinned struct{ Dir string }
	check(json.Unmarshal(download, &pinned))
	// The pinned templates are embedded and the Go tool refuses overlays in GOMODCACHE.
	generator := filepath.Join(scratch, "gqlgen")
	check(os.CopyFS(generator, os.DirFS(pinned.Dir)))
	templates, err := os.OpenRoot(filepath.Join(generator, "codegen"))
	check(err)
	defer func() { _ = templates.Close() }()

	const state = "type executionContext struct {\n"
	const build = "\tinputUnmarshalers :="
	const resolve = "\t\treturn graphql.{{ $field.ResolveFieldFunc }}"
	const declaredType = "(ctx, {{ $type.GQL.String | quote }})"
	for _, edit := range []struct {
		file, from, to string
		count          int
	}{
		{"internal!.gotpl", state, "type PlainScalarFieldsKey struct{}\n\n" + responseBuffer + state + "\tplainScalars bool\n", 1},
		{"internal!.gotpl", build, "\tec.plainScalars, _ = ctx.Value(PlainScalarFieldsKey{}).(bool)\n" + build, 1},
		{"object.gotpl", "\tdeferred := graphql.NewDeferredGroup(ctx)\n", "\tdeferred := deferredGroup(ctx, fields)\n", 1},
		{"internal!.gotpl", "\t\t\tvar buf bytes.Buffer\n\t\t\tdata.MarshalGQL(&buf)\n\t\t\tresponse.Data = buf.Bytes()",
			"\t\t\tresponse.Data = marshalResponseData(ctx, data)", 1},
		{"internal!.gotpl", "\t\t\tvar buf bytes.Buffer\n\t\t\tdata.MarshalGQL(&buf)\n\n\t\t\treturn &graphql.Response{\n\t\t\t\tData:       buf.Bytes()",
			"\t\t\treturn &graphql.Response{\n\t\t\t\tData: marshalResponseData(ctx, data)", 1},
		{"field.gotpl", resolve, plainFields + resolve, 1},
		{"type.gotpl", "graphql.AddInvalidNullError" + declaredType,
			"if ctx != nil { graphql.AddInvalidNullError" + declaredType + " }", 1},
		{"type.gotpl", "graphql.AddInvalidNullFromMarshaler" + declaredType,
			"if ctx != nil { graphql.AddInvalidNullFromMarshaler" + declaredType + " }", 1},
	} {
		content, err := templates.ReadFile(edit.file)
		check(err)
		if strings.Count(string(content), edit.from) != edit.count {
			check(fmt.Errorf("pinned gqlgen template %s changed at %q", edit.file, edit.from))
		}
		check(templates.WriteFile(edit.file, []byte(strings.ReplaceAll(string(content), edit.from, edit.to)), 0o600))
	}
	root, err := os.Getwd()
	check(err)
	check(exec.Command("go", "-C", scratch, "work", "init", root, generator).Run()) // #nosec G204 -- repository and private generator paths.
	cmd := exec.Command("go", "run", module, "generate")
	cmd.Env = append(os.Environ(), "GOWORK="+filepath.Join(scratch, "go.work"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	check(cmd.Run())
}
