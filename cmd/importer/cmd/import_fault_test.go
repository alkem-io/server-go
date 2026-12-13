package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/migrations"
)

// statementFault relays the PostgreSQL wire protocol unchanged and drops the client connection, before the server sees
// it, at the first statement (simple query or Execute) of the call site failAt names, or at its first Parse when
// failParse: pgx returns a failed prepare from Query/Exec itself, an execution failure only from the rows. A call site
// is the statement's shape after the previous statement's shape on the same connection, so one loop over legacy tables
// is one site and the same COMMIT after different work is several. It records the sites run and the sites prepared.
type statementFault struct {
	listener  net.Listener
	upstream  string
	failAt    string
	failParse bool
	shapes    *sync.Map
	mu        sync.Mutex
	sites     map[string]bool
	prepared  map[string]bool
}

func newStatementFault(t *testing.T, upstream, failAt string, failParse bool, shapes *sync.Map) *statementFault {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &statementFault{listener: listener, upstream: upstream, failAt: failAt, failParse: failParse, shapes: shapes,
		sites: map[string]bool{}, prepared: map[string]bool{}}
	var relays sync.WaitGroup
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			relays.Go(func() { p.relay(client) })
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); relays.Wait() })
	return p
}

func (p *statementFault) relay(client net.Conn) {
	defer func() { _ = client.Close() }()
	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	go func() { _, _ = io.Copy(client, server); _ = client.Close() }()
	startup, err := readMessage(client, false) // the startup message has no type byte (the DSNs disable TLS)
	if err != nil || writeAll(server, startup) != nil {
		return
	}
	parsed, bound, previous := map[string]string{}, "", ""
	for {
		message, err := readMessage(client, true)
		if err != nil {
			return
		}
		body, text := message[5:], ""
		switch message[0] {
		case 'P':
			parts := bytes.SplitN(body, []byte{0}, 3)
			parsed[string(parts[0])] = string(parts[1])
			if p.trip(p.prepared, previous+" -> "+p.statementShape(string(parts[1])), true) {
				return
			}
		case 'B':
			bound = string(bytes.SplitN(body, []byte{0}, 3)[1])
		case 'Q':
			if !bytes.HasPrefix(body, []byte("-- ping")) { // pgxpool health pings are not statements
				text = string(bytes.TrimRight(body, "\x00"))
			}
		case 'E':
			text = parsed[bound]
		}
		if text != "" {
			shape := p.statementShape(text)
			site := previous + " -> " + shape
			previous = shape
			if p.trip(p.sites, site, false) {
				return
			}
		}
		if writeAll(server, message) != nil {
			return
		}
	}
}

// seen reports the sites run or prepared so far; relays may still be closing connections when a run returns.
func (p *statementFault) seen(parse bool) map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if parse {
		return maps.Clone(p.prepared)
	}
	return maps.Clone(p.sites)
}

// trip records a site and reports whether the relay drops the connection there: at its first run or first Parse.
func (p *statementFault) trip(seen map[string]bool, site string, parse bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	first := !seen[site]
	seen[site] = true
	return first && p.failParse == parse && site == p.failAt
}

func readMessage(r io.Reader, typed bool) ([]byte, error) {
	head := 4
	if typed {
		head = 5
	}
	header := make([]byte, head)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, err
	}
	message := make([]byte, head+int(binary.BigEndian.Uint32(header[head-4:]))-4)
	copy(message, header)
	_, err := io.ReadFull(r, message[head:])
	return message, err
}

func writeAll(w io.Writer, b []byte) error {
	_, err := w.Write(b)
	return err
}

var (
	quotedName = regexp.MustCompile(`"[^"]*"`)
	literal    = regexp.MustCompile(`'[^']*'`)
	number     = regexp.MustCompile(`[0-9]+`)
)

func (p *statementFault) statementShape(text string) string {
	if shape, ok := p.shapes.Load(text); ok {
		return shape.(string)
	}
	shape := number.ReplaceAllString(literal.ReplaceAllString(quotedName.ReplaceAllString(strings.Join(strings.Fields(text), " "), `""`), "''"), "0")
	p.shapes.Store(text, shape)
	return shape
}

// TestImporterFailsClosedAtEveryStatement: a synthetic-capture run is driven to fail at every statement call site it
// reaches. Pre-commit failures must leave no receipt and no data beyond a fresh migration. Post-commit failures
// preserve the receipt and committed target. The deferred Synapse rollback does not affect a completed import.
func TestImporterFailsClosedAtEveryStatement(t *testing.T) {
	f := newImportFixture(t, "Fault author", "Fault peer")
	body := "Fault body"
	post := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body)
	capture := f.synapseCapture(t, map[uuid.UUID]bool{f.sourceComments(t, post): true})
	template := f.source.Config().ConnConfig.Database
	f.source.Close() // the source becomes the template of a fresh copy per run, since the import prepares its source
	server := f.target.Config().ConnConfig
	upstream := net.JoinHostPort(server.Host, strconv.Itoa(int(server.Port)))
	synapse := strings.TrimPrefix(readDSNDatabase(t, capture[1]), "/")

	reference := scratchPool(t, scratchDatabase(t))
	bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
	require.NoError(t, migrations.Up(bounded, reference))
	cancel()
	migrated := importedRows(t, reference)
	reference.Close()

	// Each attempt replays a prefix of the same import. Share the pure SQL normalization across attempts.
	var shapes sync.Map
	attempt := func(t *testing.T, failAt string, failParse bool) (*statementFault, string, string, error) {
		proxy := newStatementFault(t, upstream, failAt, failParse, &shapes)
		dir := t.TempDir()
		target := scratchDatabase(t)
		for name, database := range map[string]string{"source.dsn": scratchDatabase(t, template), "target.dsn": target, "synapse.dsn": synapse} {
			proxy.dsn(t, filepath.Join(dir, name), database)
		}
		output := filepath.Join(dir, "import.json")
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		err := run(ctx, []string{"import", "--source-dsn-file", filepath.Join(dir, "source.dsn"),
			"--target-dsn-file", filepath.Join(dir, "target.dsn"), "--out", output,
			"--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json"), "--synapse-dsn-file", filepath.Join(dir, "synapse.dsn")}, io.Discard)
		return proxy, target, output, err
	}
	baseline, complete, _, err := attempt(t, "", false)
	require.NoError(t, err)
	pool := scratchPool(t, complete)
	imported := importedRows(t, pool)
	pool.Close()
	require.NotEqual(t, migrated, imported)
	type fault struct {
		site  string
		parse bool
	}
	ran, prepared := baseline.seen(false), baseline.seen(true)
	faults := make([]fault, 0, len(ran)+len(prepared))
	for site := range ran {
		faults = append(faults, fault{site, false})
	}
	for site := range prepared {
		faults = append(faults, fault{site, true})
	}
	slices.SortFunc(faults, func(a, b fault) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	require.Greater(t, len(ran), 100, "the run reaches every family")
	slots := make(chan struct{}, 4)
	for i, fault := range faults {
		site := fault.site
		t.Run(fmt.Sprintf("site-%03d", i), func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			proxy, target, output, err := attempt(t, site, fault.parse)
			require.NotErrorIs(t, err, context.DeadlineExceeded, "the run hung after a failure at %q (parse %v)", site, fault.parse)
			require.True(t, proxy.seen(fault.parse)[site], "the run reached %q (parse %v)", site, fault.parse)
			pool := scratchPool(t, target)
			defer pool.Close()
			_, statErr := os.Stat(output)
			switch {
			case strings.HasSuffix(site, " -> VACUUM (ANALYZE) public.activity"):
				require.ErrorContains(t, err, "vacuum activity after the import committed")
				require.NoError(t, statErr, "the receipt is written before the vacuum")
			case err == nil:
				require.True(t, strings.HasSuffix(site, "-> rollback"), "failure at %q must fail the run", site)
			default:
				require.ErrorIs(t, statErr, os.ErrNotExist, "no receipt after a failure at %q", site)
				var migratedTarget bool
				require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass('public.entity') IS NOT NULL`).Scan(&migratedTarget))
				if migratedTarget {
					require.Equal(t, migrated, importedRows(t, pool), "nothing committed after a failure at %q", site)
				}
				return
			}
			require.NoError(t, statErr, "receipt survives a post-commit fault at %q", site)
			require.Equal(t, imported, importedRows(t, pool), "data stays committed after a fault at %q", site)
		})
	}
}

// importedRows counts tables the families write; a fresh migration holds only the platform root rows.
func importedRows(t *testing.T, pool *pgxpool.Pool) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	for _, table := range []string{"entity", "credential", "message", "audit_entry", "file", "entity_fact", "parked_actor"} {
		var n int64
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n))
		counts[table] = n
	}
	return counts
}

func (p *statementFault) dsn(t *testing.T, path, database string) {
	t.Helper()
	address, err := url.Parse(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	address.Host, address.Path, address.RawQuery = p.listener.Addr().String(), "/"+database, "sslmode=disable"
	require.NoError(t, os.WriteFile(path, []byte(address.String()), 0o600))
}

// scratchDatabase creates an empty database, or a copy of template, dropped when the test ends.
func scratchDatabase(t *testing.T, template ...string) string {
	t.Helper()
	name := "fault_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	statement := "CREATE DATABASE " + name
	if len(template) == 1 {
		statement += " TEMPLATE " + pgx.Identifier{template[0]}.Sanitize()
	}
	maintenanceExec(t, statement)
	t.Cleanup(func() { maintenanceExec(t, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	return name
}

func maintenanceExec(t *testing.T, statement string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	cfg.Database = "postgres"
	ctx := context.WithoutCancel(t.Context()) // also runs from cleanups, after the test context ends
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, statement)
	require.NoError(t, err)
}

func scratchPool(t *testing.T, database string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	cfg.ConnConfig.Database = database
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	return pool
}

func readDSNDatabase(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- test-owned DSN file.
	require.NoError(t, err)
	address, err := url.Parse(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	return address.Path
}
