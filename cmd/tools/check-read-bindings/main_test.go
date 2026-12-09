package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDriverTimingHooksCanDiscardButNotUseDatabaseCapabilities(t *testing.T) {
	root := boundaryFixtureRoot(t, "")
	writeBoundaryFile(t, root, "internal/adapter/postgres/tracer.go", `package postgres
import ("github.com/jackc/pgx/v5"; "github.com/jackc/pgx/v5/pgxpool")
type timingTracer struct{}
func (timingTracer) TraceAcquireStart(_ *pgxpool.Pool) {}
func (timingTracer) TraceAcquireEnd(pool *pgxpool.Pool) { _ = pool }
func (timingTracer) TracePrepareStart(_ *pgx.Conn) { var conn *pgx.Conn; _ = conn }
func (timingTracer) TracePrepareEnd(_ *pgx.Conn) {}
`)
	var stdout, stderr bytes.Buffer
	if run(root, nil, &stdout, &stderr) == 0 {
		t.Fatal("expected the named parameter and raw local to fail")
	}
	for _, name := range []string{"TraceAcquireEnd", "TracePrepareStart"} {
		if !strings.Contains(stderr.String(), "tracer.go:timingTracer."+name+": raw database capability outside scope") {
			t.Errorf("%s failed to reject usable raw type: %s", name, stderr.String())
		}
	}
	for _, name := range []string{"TraceAcquireStart", "TracePrepareEnd"} {
		if strings.Contains(stderr.String(), "tracer.go:timingTracer."+name) {
			t.Errorf("%s rejected a discarded driver argument: %s", name, stderr.String())
		}
	}
}

func TestTypedBoundariesRejectQueryAndConnectionEscapes(t *testing.T) {
	for _, tc := range []struct{ name, source, want string }{
		{"method value", `func(s *Store)Read()func(){return s.pool.Query}`, "raw database capability outside scope"},
		{"acquired connection", `func(s *Store)Read(){conn:=s.pool.Acquire();conn.Query()}`, "raw database capability outside scope"},
		{"constructor method value", `func(s *Store)Read(){factory:=sqlc.New;_=factory(s.pool)}`, "query construction outside bound scope"},
		{"scope factory alias", `func(s *Store)Read(){factory:=scope.New;_=factory(s.pool)}`, "scope construction outside composition root"},
		{"post-verdict metadata new caller", `func(s *Store)DownloadFile(){};func(s *Store)Read(){read:=s.DownloadFile;read()}`, "file metadata read outside the post-verdict caller"},
		{"post-verdict metadata third caller with an allowed method name", `type FileDownloadService struct{s *Store};func(s *Store)DownloadFile(){};func(f *FileDownloadService)readContent(){read:=f.s.DownloadFile;read()}`, "file metadata read outside the post-verdict caller"},
		{"outer context capture", `func(s *Store)Read(ctx context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=ctx;return nil})}`, "captured context outside bound callback"},
		{"aliased callback capture", `type readCallback=func(context.Context,*BoundStore)error;func(s *Store)Read(ctx context.Context){cb:=readCallback(func(inner context.Context,_ *BoundStore)error{_=ctx;return nil});_=s.WithReadTransaction(ctx,cb)}`, "captured context outside bound callback"},
		{"wrapped context capture", `type Wrapped interface{context.Context};func(s *Store)Read(ctx Wrapped){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=ctx;return nil})}`, "captured context outside bound callback"},
		{"root function value", `func(s *Store)Read(ctx context.Context){freshRoot:=context.Background;_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=freshRoot();return nil})}`, "fresh root context outside main"},
		{"root helper", `func fresh()context.Context{return context.Background()};func(s *Store)Read(ctx context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=fresh();return nil})}`, "context expression is not derived from the bound callback"},
		{"global context", `var saved context.Context`, "package-level context is forbidden"},
		{"received context", `func(s *Store)Read(ctx context.Context,contexts <-chan context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{other:=<-contexts;_=other;return nil})}`, "context expression is not derived from the bound callback"},
		{"asserted context", `func(s *Store)Read(ctx context.Context,stored any){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=stored.(context.Context);return nil})}`, "context expression is not derived from the bound callback"},
		{"indexed context", `func(s *Store)Read(ctx context.Context,stored []context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=stored[0];return nil})}`, "context expression is not derived from the bound callback"},
		{"callback context reassignment", `func(s *Store)Read(ctx context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{inner=ctx;return nil})}`, "context assignment is not derived from the bound callback"},
		{"declared captured context", `func(s *Store)Read(ctx context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{var other context.Context=ctx;_=other;return nil})}`, "context assignment is not derived from the bound callback"},
		{"nested callback capture", `func(s *Store)Read(ctx context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{return s.WithReadTransaction(inner,func(nested context.Context,_ *BoundStore)error{_=inner;return nil})})}`, "captured context outside bound callback"},
		{"constructor function value", `func(s *Store)Read(ctx context.Context){derive:=context.WithoutCancel;_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=derive(inner);return nil})}`, "context expression is not derived from the bound callback"},
		{"context-only callback capture", `func(s *Store)Read(ctx context.Context){read:=func(inner context.Context)error{_=ctx;return nil};_=read(ctx)}`, "captured context outside bound callback"},
		{"unknown capability callback capture", `type NewlyDeclaredCapability struct{};func(s *Store)Read(ctx context.Context){read:=func(inner context.Context,_ NewlyDeclaredCapability)(int,error){_=ctx;return 0,nil};_,_=read(ctx,NewlyDeclaredCapability{})}`, "captured context outside bound callback"},
		{"contextless thunk capture", `func(s *Store)Read(ctx context.Context){thunk:=func()error{return s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{return nil})};_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{return thunk()})}`, "captured context outside bound callback"},
		{"context after first parameter", `func(s *Store)Read(ctx context.Context){thunk:=func(_ int,own context.Context)error{_=ctx;return nil};_=thunk(0,ctx)}`, "captured context outside bound callback"},
		{"captured request context", `func(s *Store)Read(outer *http.Request){handler:=func(w http.ResponseWriter,r *http.Request){_=outer.Context()};_=handler}`, "context expression is not derived from the bound callback"},
		{"reassigned request context", `func(s *Store)Read(outer *http.Request){handler:=func(w http.ResponseWriter,r *http.Request){r=outer;_=r.Context()};_=handler}`, "request assignment is not derived from its own parameter"},
		{"decorated captured context", `func(s *Store)Read(ctx context.Context){handler:=func(w http.ResponseWriter,r *http.Request){_=app.WithActor(ctx,app.ActorContext{})};_=handler}`, "captured context outside bound callback"},
		{"unknown request context helper", `func unknown(ctx context.Context)context.Context{return ctx};func(s *Store)Read(ctx context.Context){handler:=func(w http.ResponseWriter,r *http.Request){_=unknown(r.Context())};_=handler}`, "context expression is not derived from the bound callback"},
		{"launcher inside callback", `func(s *Store)Read(ctx context.Context){group:=singleflight.Group{};_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=group.DoChan("key",func()(any,error){return nil,nil});return nil})}`, "contextless launcher inside context-scoped callback"},
		{"fresh callback context", `func(s *Store)Read(ctx context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{_=context.Background();return nil})}`, "fresh root context outside main"},
		{"raw transaction", `func(s *Store)Read(tx pgx.Tx){_=tx.Conn()}`, "raw database capability outside scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := boundaryFixture(t, tc.source)
			found := false
			for _, finding := range findings {
				if strings.Contains(finding, tc.want) {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing %q in %v", tc.want, findings)
			}
		})
	}
}

func boundaryFixture(t *testing.T, source string, scopeMutation ...string) []string {
	t.Helper()
	root := boundaryFixtureRoot(t, source, scopeMutation...)
	var stdout, stderr bytes.Buffer
	status := run(root, nil, &stdout, &stderr)
	if status == 0 {
		return nil
	}
	return strings.FieldsFunc(stderr.String(), func(r rune) bool { return r == '\n' })
}

func boundaryFixtureRoot(t *testing.T, source string, scopeMutation ...string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":                               "module github.com/alkem-io/server-go\n\ngo 1.26\nrequire golang.org/x/sync v0.0.0\nreplace golang.org/x/sync => ./sync\nrequire github.com/jackc/pgx/v5 v5.0.0\nreplace github.com/jackc/pgx/v5 => ./pgx\n",
		"sync/go.mod":                          "module golang.org/x/sync\n\ngo 1.26\n",
		"sync/singleflight/group.go":           "package singleflight;type Group struct{};func(*Group)DoChan(string,func()(any,error))<-chan any{return nil}",
		"internal/app/context.go":              "package app;import \"context\";type ActorContext struct{};func WithActor(ctx context.Context,_ ActorContext)context.Context{return ctx}",
		"pgx/go.mod":                           "module github.com/jackc/pgx/v5\n\ngo 1.26\n",
		"pgx/pgx.go":                           "package pgx;type Conn struct{};func(*Conn)Query(){};type Tx interface{Conn()*Conn}",
		"pgx/pgxpool/pool.go":                  "package pgxpool;import \"github.com/jackc/pgx/v5\";type Pool struct{};func(*Pool)Query(){};func(*Pool)Acquire()*pgx.Conn{return nil};func(*Pool)Begin()*pgx.Conn{return nil};func(*Pool)BeginTx()*pgx.Conn{return nil}",
		"internal/adapter/postgres/sqlc/db.go": "package sqlc;type Queries struct{};func New(any)*Queries{return &Queries{}}",
		"internal/adapter/postgres/scope/source.go": "package scope;import \"github.com/jackc/pgx/v5/pgxpool\";import \"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc\";type Unbound struct{};type Source struct{pool *pgxpool.Pool};func New(pool *pgxpool.Pool)*Source{return &Source{pool}};func NewIdentityQueries(s *Source){_=sqlc.New(s.pool)}",
		"internal/adapter/postgres/store.go":        "package postgres;import \"github.com/jackc/pgx/v5/pgxpool\";type Store struct{pool *pgxpool.Pool}",
		"internal/adapter/postgres/read.go": `package postgres
import "github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
import "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
import "github.com/jackc/pgx/v5"
import "context"
import "net/http"
import "github.com/alkem-io/server-go/internal/app"
import "golang.org/x/sync/singleflight"
var _ *http.Request;var _=app.WithActor;var _ singleflight.Group
type BoundStore struct{}
func(s *Store)WithReadTransaction(ctx context.Context,read func(context.Context,*BoundStore)error)error{return nil}
var _=sqlc.Queries{};var _ *scope.Source;var _ pgx.Tx
` + source,
	}
	if len(scopeMutation) > 0 {
		files["internal/adapter/postgres/scope/source.go"] += scopeMutation[0]
	}
	for name, contents := range files {
		writeBoundaryFile(t, root, name, contents)
	}
	return root
}

func writeBoundaryFile(t *testing.T, root, path, contents string) {
	t.Helper()
	fixtureRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixtureRoot.MkdirAll(filepath.Dir(path), 0750); err != nil {
		_ = fixtureRoot.Close()
		t.Fatal(err)
	}
	if err := fixtureRoot.WriteFile(path, []byte(contents), 0600); err != nil {
		_ = fixtureRoot.Close()
		t.Fatal(err)
	}
	if err := fixtureRoot.Close(); err != nil {
		t.Fatal(err)
	}
}

func readBoundaryFile(t *testing.T, root, path string) string {
	t.Helper()
	fixtureRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	contents, readErr := fixtureRoot.ReadFile(path)
	closeErr := fixtureRoot.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	return string(contents)
}

func checkerRun(t *testing.T, root string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	return run(root, args, &stdout, &stderr), stdout.String(), stderr.String()
}

func TestCheckerCLIFailClosedCapabilityMutants(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(t *testing.T, root string)
	}{
		{
			name: "missing Store", want: "Store declaration missing",
			mutate: func(t *testing.T, root string) {
				writeBoundaryFile(t, root, "internal/adapter/postgres/store.go", "package postgres\n")
				writeBoundaryFile(t, root, "internal/adapter/postgres/read.go", "package postgres\n")
			},
		},
		{
			name: "nonstruct Store", want: "Store is not a struct",
			mutate: func(t *testing.T, root string) {
				writeBoundaryFile(t, root, "internal/adapter/postgres/store.go", "package postgres\ntype Store int\n")
				writeBoundaryFile(t, root, "internal/adapter/postgres/read.go", "package postgres\n")
			},
		},
		{
			name: "root query field", want: "Store exposes root query access through q",
			mutate: func(t *testing.T, root string) {
				writeBoundaryFile(t, root, "internal/adapter/postgres/store.go", `package postgres
import "github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
type Store struct{q *sqlc.Queries}
`)
				writeBoundaryFile(t, root, "internal/adapter/postgres/read.go", "package postgres\n")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := boundaryFixtureRoot(t, "")
			tc.mutate(t, root)
			status, _, stderr := checkerRun(t, root)
			if status != 1 || !strings.Contains(stderr, tc.want) {
				t.Fatalf("status=%d stderr=%q, want %q", status, stderr, tc.want)
			}
		})
	}
}

func TestNewScopePoolEntryMustUseTheGuardedExecutor(t *testing.T) {
	for _, operation := range []string{"Query", "Acquire", "Begin", "BeginTx"} {
		t.Run(operation, func(t *testing.T) {
			source := ";func(s *Source)escape(){method:=s.pool." + operation + ";method()}"
			findings := boundaryFixture(t, "", source)
			found := false
			for _, finding := range findings {
				if strings.Contains(finding, "pool acquisition outside guarded executor: "+operation) {
					found = true
				}
			}
			if !found {
				t.Fatalf("unprotected %s accepted: %v", operation, findings)
			}
		})
	}
}

func TestCallbackContextDerivationsRemainAllowed(t *testing.T) {
	findings := boundaryFixture(t, `func(s *Store)Read(ctx context.Context){_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{var alias context.Context=inner;var child,cancel=context.WithCancel(alias);defer cancel();derived:=(context.WithoutCancel)((child));func(own context.Context){_=own}(derived);return nil})}`)
	for _, finding := range findings {
		if strings.Contains(finding, "context") {
			t.Fatal(finding)
		}
	}
}

func TestRequestAndExplicitParameterContextsRemainAllowed(t *testing.T) {
	findings := boundaryFixture(t, `func(s *Store)Read(ctx context.Context){handler:=func(w http.ResponseWriter,r *http.Request){derived:=app.WithActor(r.Context(),app.ActorContext{});_=derived;_=r.WithContext(r.Context())};_=handler;thunk:=func(own context.Context)error{return s.WithReadTransaction(own,func(inner context.Context,_ *BoundStore)error{return nil})};_=s.WithReadTransaction(ctx,func(inner context.Context,_ *BoundStore)error{return thunk(inner)})}`)
	for _, finding := range findings {
		if strings.Contains(finding, "context") {
			t.Fatal(finding)
		}
	}
}

func TestParenthesizedRequestCallsRefuseCanonicalForms(t *testing.T) {
	for _, tc := range []struct {
		name, source, want string
	}{
		{"own context", `func(s *Store)Read(){handler:=func(_ http.ResponseWriter,r *http.Request){_=(r.Context)()};_=handler}`, "non-canonical request context call; write r.Context() / r.WithContext(ctx)"},
		{"own with context", `func(s *Store)Read(){handler:=func(_ http.ResponseWriter,r *http.Request){_=(r.WithContext)(r.Context())};_=handler}`, "non-canonical request context call; write r.Context() / r.WithContext(ctx)"},
		{"captured context", `func(s *Store)Read(outer *http.Request){handler:=func(_ http.ResponseWriter,r *http.Request){_=(outer.Context)()};_=handler}`, "non-canonical request context call; write r.Context() / r.WithContext(ctx)"},
		{"captured canonical", `func(s *Store)Read(outer *http.Request){handler:=func(_ http.ResponseWriter,r *http.Request){_=outer.WithContext(r.Context())};_=handler}`, "request expression is not derived from its own parameter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := boundaryFixture(t, tc.source)
			if !slices.ContainsFunc(findings, func(finding string) bool { return strings.Contains(finding, tc.want) }) {
				t.Fatalf("missing %q in %v", tc.want, findings)
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write refused") }

func TestCensusOutputWriteFailureIsReturned(t *testing.T) {
	root := boundaryFixtureRoot(t, "")
	var stderr bytes.Buffer
	if status := run(root, []string{"-context-roots"}, failingWriter{}, &stderr); status != 1 || !strings.Contains(stderr.String(), "write refused") {
		t.Fatalf("context roots output error: status=%d stderr=%q", status, stderr.String())
	}
	stderr.Reset()
	if status := run(root, []string{"-census"}, failingWriter{}, &stderr); status != 1 || !strings.Contains(stderr.String(), "write refused") {
		t.Fatalf("census output error: status=%d stderr=%q", status, stderr.String())
	}
}

func TestCheckerCLICommandFailuresAndCensuses(t *testing.T) {
	root := boundaryFixtureRoot(t, "")
	writeBoundaryFile(t, root, "internal/adapter/postgres/store.go", "package postgres\ntype Store struct{}\n")
	writeBoundaryFile(t, root, "internal/adapter/postgres/read.go", "package postgres\n")
	for _, args := range [][]string{{"-context-roots"}, {"-census"}} {
		status, stdout, stderr := checkerRun(t, root, args...)
		if status != 0 || stderr != "" || !strings.HasSuffix(stdout, "\n") {
			t.Fatalf("args=%v status=%d stdout=%q stderr=%q", args, status, stdout, stderr)
		}
	}
	var stderr bytes.Buffer
	if status := run(root, []string{"-unknown"}, &bytes.Buffer{}, &stderr); status != 2 || !strings.Contains(stderr.String(), "flag provided but not defined") {
		t.Fatalf("bad flag: status=%d stderr=%q", status, stderr.String())
	}
	stderr.Reset()
	if status := run(filepath.Join(root, "missing"), nil, &bytes.Buffer{}, &stderr); status != 1 {
		t.Fatalf("missing root: status=%d stderr=%q", status, stderr.String())
	}
	stderr.Reset()
	if status := run(root, nil, failingWriter{}, &stderr); status != 1 || !strings.Contains(stderr.String(), "write refused") {
		t.Fatalf("normal output error: status=%d stderr=%q", status, stderr.String())
	}
}

func TestCheckedViewCannotGainAnUndeclaredAuthorityConstructor(t *testing.T) {
	surface := `;type View struct{};func(*View)Use(){};func(*View)EvaluateAuthorization(){};type Session struct{};func(*Session)Write(){};func(*Source)Read(){}`
	baseline := boundaryFixture(t, ``)
	if findings := boundaryFixture(t, ``, surface); !slices.Equal(findings, baseline) {
		t.Fatalf("checked surface added findings: %v vs %v", findings, baseline)
	}
	for _, extra := range []string{`;func(*View)Refresh(){}`, `;func(*View)Context(){}`, `;func Bind(){}`, `;func(*Source)EvaluateAuthorization(){}`, `;func(*Session)EvaluateAuthorization(){}`} {
		findings := boundaryFixture(t, ``, surface+extra)
		found := false
		for _, finding := range findings {
			found = found || strings.Contains(finding, "undeclared exported capability")
		}
		if !found {
			t.Fatalf("authority constructor escaped: %s: %v", extra, findings)
		}
	}
	findings := boundaryFixture(t, `func(s *Store)Read(){_=sqlc.New(1)}`)
	found := false
	for _, finding := range findings {
		found = found || strings.Contains(finding, "query constructor requires the checked bound view")
	}
	if !found {
		t.Fatalf("unverified query executor escaped: %v", findings)
	}
}

func TestRowsConnectionIsAllowedOnlyWithTheExactNilProof(t *testing.T) {
	baseline := boundaryFixture(t, ``)
	for _, test := range []struct {
		name, source string
		valid        bool
	}{
		{"literal nil", `type boundedRows struct{};func(*boundedRows)Conn()*pgx.Conn{return nil}`, true},
		{"different return", `type boundedRows struct{connection *pgx.Conn};func(r *boundedRows)Conn()*pgx.Conn{return r.connection}`, false},
		{"extra statement", `type boundedRows struct{};func(*boundedRows)Conn()*pgx.Conn{_=1;return nil}`, false},
		{"other receiver", `type otherRows struct{};func(*otherRows)Conn()*pgx.Conn{return nil}`, false},
		{"other method", `type boundedRows struct{};func(*boundedRows)RawConn()*pgx.Conn{return nil}`, false},
		{"value receiver", `type boundedRows struct{};func(boundedRows)Conn()*pgx.Conn{return nil}`, false},
		{"extra parameter", `type boundedRows struct{};func(*boundedRows)Conn(int)*pgx.Conn{return nil}`, false},
		{"second result", `type boundedRows struct{};func(*boundedRows)Conn()(*pgx.Conn,error){return nil,nil}`, false},
		{"non-return body", `type boundedRows struct{};func(*boundedRows)Conn()*pgx.Conn{panic("unproven")}`, false},
		{"shadowed nil", `var nil *pgx.Conn;type boundedRows struct{};func(*boundedRows)Conn()*pgx.Conn{return nil}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := boundaryFixtureRoot(t, ``)
			writeBoundaryFile(t, root, "internal/adapter/postgres/scope/result.go", `package scope;import "github.com/jackc/pgx/v5";`+test.source)
			_, _, stderr := checkerRun(t, root)
			findings := strings.FieldsFunc(stderr, func(r rune) bool { return r == '\n' })
			if test.valid {
				if !slices.Equal(findings, baseline) {
					t.Fatalf("nil proof changed unrelated findings: %v vs %v", findings, baseline)
				}
				return
			}
			if !strings.Contains(stderr, "exported raw database capability") {
				t.Fatalf("raw result escaped exact nil proof: %s", stderr)
			}
		})
	}
}

// TestPostVerdictDownloadCallersAreExactlyNamed: the download read has exactly two callers, each by its full name; the trusted
// internal content-batch exception never widens to a pattern.
func TestPostVerdictDownloadCallersAreExactlyNamed(t *testing.T) {
	names := make([]string, 0, len(postVerdictDownloadCallers))
	for name := range postVerdictDownloadCallers {
		names = append(names, name)
	}
	slices.Sort(names)
	want := []string{"internal/app/file_download.go:FileDownloadService.Open", "internal/app/file_download.go:FileDownloadService.readContent"}
	if !slices.Equal(names, want) {
		t.Fatalf("download read callers %v, want exactly %v", names, want)
	}
}
