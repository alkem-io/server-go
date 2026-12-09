package migrations

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/stub"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type unlistable struct{}

func (unlistable) Open(string) (fs.File, error) { return nil, fs.ErrPermission }

type unopenable struct{ fstest.MapFS }

func (unopenable) Open(string) (fs.File, error) { return nil, fs.ErrPermission }

type errorWithoutText struct {
	cause error
	read  *bool
}

func (e errorWithoutText) Error() string {
	*e.read = true
	return "translated outer migration failure"
}
func (e errorWithoutText) Unwrap() error { return e.cause }

func TestSealFailureDoesNotReadErrorText(t *testing.T) {
	typed := []struct {
		name string
		err  *pgconn.PgError
	}{
		{"seal foreign key without text", &pgconn.PgError{Code: "23503", ConstraintName: "migration_seal_k_fkey"}},
		{"seal foreign key with translated text", &pgconn.PgError{Code: "23503", ConstraintName: "migration_seal_k_fkey", Message: "la contrainte de cle etrangere est violee"}},
		{"lost seal without text", &pgconn.PgError{Code: "AKG01"}},
		{"lost seal with translated text", &pgconn.PgError{Code: "AKG01", Message: "le sceau de migration est perdu"}},
		{"savepoint without text", &pgconn.PgError{Code: "25P01"}},
		{"savepoint with translated text", &pgconn.PgError{Code: "25P01", Message: "SAVEPOINT ne peut etre utilise hors transaction"}},
	}
	for _, c := range typed {
		t.Run(c.name, func(t *testing.T) {
			read := false
			err := errorWithoutText{cause: database.Error{OrigErr: c.err}, read: &read}
			require.True(t, sealFailure(err))
			require.False(t, read)
		})
	}
	for locale, message := range translatedSealGone {
		t.Run(locale, func(t *testing.T) {
			read := false
			err := errorWithoutText{cause: database.Error{OrigErr: &pgconn.PgError{Code: "42P01", Message: message}}, read: &read}
			require.False(t, sealFailure(err))
			require.False(t, read)
		})
	}
}

var translatedSealGone = map[string]string{
	"de_DE": `Relation »pg_temp.migration_seal« existiert nicht`,
	"fr_FR": `la relation « pg_temp.migration_seal » n'existe pas`,
	"ja_JP": `リレーション"pg_temp.migration_seal"は存在しません`,
	"ru_RU": `отношение "pg_temp.migration_seal" не существует`,
	"es_ES": `no existe la relación «pg_temp.migration_seal»`,
	"zh_CN": `关系 "pg_temp.migration_seal" 不存在`,
	"tr_TR": `"pg_temp.migration_seal" nesnesi mevcut değil`,
	"uk_UA": `відношення "pg_temp.migration_seal" не існує`,
	"ko_KR": `"pg_temp.migration_seal" 이름의 릴레이션(relation)이 없습니다`,
	"pl_PL": `relacja "pg_temp.migration_seal" nie istnieje`,
	"it_IT": `la relazione "pg_temp.migration_seal" non esiste`,
	"sv_SE": `relationen "pg_temp.migration_seal" existerar inte`,
}

func TestUnreadableMigrationsRefuseWithTheirCause(t *testing.T) {
	_, err := stamps(unlistable{})
	require.ErrorIs(t, err, fs.ErrPermission)
	_, err = stamps(unopenable{fstest.MapFS{"0001_first.up.sql": {}}})
	require.ErrorIs(t, err, fs.ErrPermission)
}

func TestMissingEmbeddedMigrationRefusesBeforeDatabaseAccess(t *testing.T) {
	installed := FS
	t.Cleanup(func() { FS = installed })
	FS = embed.FS{}
	_, err := Fingerprint()
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.ErrorIs(t, Check(context.Background(), nil), fs.ErrNotExist)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.ErrorIs(t, Up(ctx, nil), fs.ErrNotExist)
}

func TestMissingMigrationCannotProduceAStampWithoutItsBody(t *testing.T) {
	files, err := iofs.New(FS, ".")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, files.Close()) })
	source := stampedSource{Driver: files}
	body, _, err := source.ReadUp(0)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Nil(t, body)
}

func TestAVersionWithoutAStampIsNotServed(t *testing.T) {
	files, err := iofs.New(FS, ".")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, files.Close()) })
	body, _, err := (&stampedSource{Driver: files, digests: map[uint]string{}}).ReadUp(1)
	require.ErrorContains(t, err, "no stamp")
	require.Nil(t, body)
}

func TestBookkeepingCannotClaimAVersionTheStampDoesNotProve(t *testing.T) {
	stamped, populated, failure := "stamped", true, error(nil)
	versions := ledger{chain: []stamp{{version: 1, digest: "first"}, {version: 2, digest: "second"}}, live: func() (string, bool, error) { return stamped, populated, failure }}
	driver := &provenDriver{versions: versions}
	require.ErrorContains(t, driver.SetVersion(1, false), "matches no embedded version")
	stamped = "first"
	require.ErrorContains(t, driver.SetVersion(2, false), "the schema stamp proves 1")
	stamped, populated = "standard public schema", false
	require.ErrorContains(t, driver.SetVersion(1, false), "the schema stamp proves -1")
	failure = errors.New("stamp unreadable")
	require.ErrorIs(t, driver.SetVersion(1, false), failure)
}

func TestSettleRepairsOnlyAnInterruptedRunTheStampExplains(t *testing.T) {
	files, err := iofs.New(fstest.MapFS{"0001_first.up.sql": {}}, ".")
	require.NoError(t, err)
	chain := []stamp{{version: 1, digest: "first"}, {version: 2, digest: "second"}}
	for name, tc := range map[string]struct {
		version, settled int
		dirty, populated bool
		stamp, failure   string
	}{
		"never migrated":                 {version: -1, settled: -1},
		"clean":                          {version: 2, settled: 2, populated: true, stamp: "second"},
		"committed, acknowledgment lost": {version: 2, settled: 2, dirty: true, populated: true, stamp: "second"},
		"rolled back":                    {version: 2, settled: 1, dirty: true, populated: true, stamp: "first"},
		"first version rolled back":      {version: 1, settled: -1, dirty: true, stamp: "standard public schema"},
		"stamp matches no version":       {version: 2, settled: 2, dirty: true, populated: true, stamp: "foreign", failure: "matches no embedded version"},
		"no run could have left it":      {version: 7, settled: 7, dirty: true, populated: true, stamp: "first", failure: "not an interrupted run"},
		"stamp ahead of the dirty run":   {version: 1, settled: 1, dirty: true, populated: true, stamp: "second", failure: "not an interrupted run"},
	} {
		t.Run(name, func(t *testing.T) {
			bookkeeping := &stub.Stub{CurrentVersion: tc.version, IsDirty: tc.dirty}
			versions := ledger{chain: chain, live: func() (string, bool, error) { return tc.stamp, tc.populated, nil }}
			runner, err := migrate.NewWithInstance("iofs", files, "stub", &provenDriver{Driver: bookkeeping, versions: versions})
			require.NoError(t, err)
			if err := versions.settle(runner); tc.failure == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.failure)
			}
			require.Equal(t, tc.settled, bookkeeping.CurrentVersion)
			require.Equal(t, tc.failure != "", bookkeeping.IsDirty)
		})
	}
}
