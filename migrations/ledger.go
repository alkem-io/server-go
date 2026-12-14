package migrations

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgconn"
)

// A stamp is the schema comment a version's transaction leaves: the sha256 over every up body applied through that
// version, so the live comment names exactly which versions are committed.
type stamp struct {
	version uint
	digest  string
}

func stamps(fsys fs.FS) (chain []stamp, err error) {
	files, err := iofs.New(fsys, ".")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, files.Close()) }()
	digest := ""
	version, err := files.First()
	for ; err == nil; version, err = files.Next(version) {
		reader, _, readErr := files.ReadUp(version)
		var body []byte
		if readErr == nil {
			body, readErr = io.ReadAll(reader)
			readErr = errors.Join(readErr, reader.Close())
		}
		if readErr != nil {
			return nil, readErr
		}
		digest = fmt.Sprintf("%x", sha256.Sum256([]byte(digest+string(body))))
		chain = append(chain, stamp{version: version, digest: digest})
	}
	if len(chain) == 0 || !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("embedded up migrations: %w", err)
	}
	return chain, nil
}

// ledger reads the versions the live schema stamp proves committed; golang-migrate's bookkeeping may only follow it.
type ledger struct {
	chain []stamp
	live  func() (stamp string, populated bool, err error)
}

func (l ledger) head() string { return l.chain[len(l.chain)-1].digest }

func (l ledger) digests() map[uint]string {
	digests := make(map[uint]string, len(l.chain))
	for _, s := range l.chain {
		digests[s.version] = s.digest
	}
	return digests
}

// version is the highest version a stamp proves committed. A schema holding nothing yet proves none, whatever its comment.
func (l ledger) version(live string, populated bool) (int, bool) {
	for _, s := range l.chain {
		if s.digest == live {
			return int(s.version), true
		}
	}
	return database.NilVersion, !populated
}

func (l ledger) proven() (int, error) {
	live, populated, err := l.live()
	if err != nil {
		return 0, err
	}
	version, known := l.version(live, populated)
	if !known {
		return 0, fmt.Errorf("schema stamp %q matches no embedded version", live)
	}
	return version, nil
}

// interrupted reports whether a dirty version can be the footprint of a run that stopped inside its own
// transaction: the stamp then proves that version (committed) or the one before it (rolled back).
func (l ledger) interrupted(dirty uint, proven int) bool {
	previous := database.NilVersion
	for _, s := range l.chain {
		if s.version == dirty {
			return proven == int(dirty) || proven == previous
		}
		previous = int(s.version)
	}
	return false
}

// apply repairs a dirty row from the old runner once. New runs never persist a dirty row.
func (l ledger) apply(runner *migrate.Migrate) error {
	for retried := false; ; retried = true {
		err := runner.Up()
		if err == nil || errors.Is(err, migrate.ErrNoChange) {
			return nil
		}
		if retried || !errors.As(err, new(migrate.ErrDirty)) {
			return err
		}
		if settled := l.settle(runner); settled != nil {
			return errors.Join(err, settled)
		}
	}
}

// sealFailure recognizes only the typed errors PostgreSQL emits when a body ends its enclosing block or loses its seal.
func sealFailure(err error) bool {
	var failed database.Error
	var postgres *pgconn.PgError
	if !errors.As(err, &failed) || !errors.As(failed.OrigErr, &postgres) {
		return false
	}
	return postgres.Code == "AKG01" || postgres.Code == "25P01" ||
		(postgres.Code == "23503" && postgres.ConstraintName == "migration_seal_k_fkey")
}

func (l ledger) settle(runner *migrate.Migrate) error {
	version, dirty, err := runner.Version()
	if err != nil || !dirty {
		if errors.Is(err, migrate.ErrNilVersion) {
			return nil
		}
		return err
	}
	proven, err := l.proven()
	if err != nil {
		return err
	}
	if !l.interrupted(version, proven) {
		return fmt.Errorf("dirty version %d is not an interrupted run: the schema stamp proves %d", version, proven)
	}
	return runner.Force(proven)
}

// provenDriver tracks the pending version in memory. An ordinary run writes its only version row in ReadUp's
// transaction. SetVersion can persist a row only when repairing an interrupted run of the previous runner.
type provenDriver struct {
	database.Driver
	versions ledger
	target   int
}

func (d *provenDriver) Run(body io.Reader) error {
	err := d.Driver.Run(body)
	if sealFailure(err) {
		return fmt.Errorf("migration %d body contains transaction control: %w", d.target, err)
	}
	return err
}

func (d *provenDriver) Version() (int, bool, error) {
	version, dirty, err := d.Driver.Version()
	if err == nil && !dirty {
		err = d.requireStamp(version)
	}
	return version, dirty, err
}

func (d *provenDriver) SetVersion(version int, dirty bool) error {
	if dirty {
		d.target = version
		return nil
	}
	if err := d.requireStamp(version); err != nil {
		return err
	}
	current, wasDirty, err := d.Driver.Version()
	if err != nil {
		return err
	}
	if wasDirty && d.versions.interrupted(uint(current), version) {
		return d.Driver.SetVersion(version, false)
	}
	if wasDirty || current != version {
		return fmt.Errorf("migration bookkeeping is %d (dirty=%t), expected %d clean", current, wasDirty, version)
	}
	return nil
}

func (d *provenDriver) requireStamp(version int) error {
	proven, err := d.versions.proven()
	if err == nil && proven != version {
		err = fmt.Errorf("refusing clean version %d: the schema stamp proves %d", version, proven)
	}
	return err
}
