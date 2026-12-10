// Package redis implements the session.Store port on go-redis v9.
// Key prefix and TTL semantics follow the
// old server: EXPIRE = min(idle TTL, time to the absolute ceiling).
package redis

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/session"
)

// keyPrefix matches the old server (session-store.redis.ts) — parity is
// cosmetic here (sessions are never shared across servers) but keeps ops
// tooling and debugging muscle memory intact.
const keyPrefix = "alkemio:sid:"

// tombstoneTTL mirrors upstream SESSION_TOMBSTONE_TTL_S: long enough for
// stale tabs to read an explicit "terminated" instead of anonymous.
const tombstoneTTL = 300 * time.Second

type Store struct {
	rdb          *goredis.Client
	idleTTL      time.Duration
	guestIdleTTL time.Duration
	now          func() time.Time
}

func NewStore(rdb *goredis.Client, idleTTL, guestIdleTTL time.Duration) *Store {
	return &Store{rdb: rdb, idleTTL: idleTTL, guestIdleTTL: guestIdleTTL, now: time.Now}
}

// record is the wire shape: a live session OR a tombstone (terminated_*set).
type record struct {
	session.Session
	TerminatedAt     int64  `json:"terminated_at,omitempty"`
	TerminatedReason string `json:"terminated_reason,omitempty"`
}

func (r record) terminatedError() *session.TerminatedError {
	return &session.TerminatedError{Reason: r.TerminatedReason, At: r.TerminatedAt}
}

func (s *Store) ttl(sess *session.Session) time.Duration {
	idle := s.idleTTL
	if sess.Sub == uuid.Nil {
		idle = s.guestIdleTTL
	}
	return max(time.Second, min(idle, time.Until(time.Unix(sess.AbsoluteExpiresAt, 0))))
}

func (s *Store) Create(ctx context.Context, sess *session.Session) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("session sid: %w", err)
	}
	sid := base64.RawURLEncoding.EncodeToString(raw)
	if err := s.write(ctx, sid, sess); err != nil {
		return "", err
	}
	return sid, nil
}

// payload is the session as go-redis writes it: the JSON record, with any encoding failure reported by the command.
type payload struct{ *session.Session }

func (p payload) MarshalBinary() ([]byte, error) {
	raw, err := json.Marshal(p.Session) //nolint:gosec // the session record IS the server-side token store
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (s *Store) write(ctx context.Context, sid string, sess *session.Session) error {
	raw, err := (payload{sess}).MarshalBinary()
	if err != nil {
		return fmt.Errorf("session write: %w", err)
	}
	pipe := s.rdb.TxPipeline()
	pipe.Set(ctx, keyPrefix+sid, raw, s.ttl(sess))
	if sess.Sub != uuid.Nil {
		index := subjectSessionsKey(sess.Sub)
		absolute := max(time.Second, time.Until(time.Unix(sess.AbsoluteExpiresAt, 0)))
		pipe.ZRemRangeByScore(ctx, index, "-inf", strconv.FormatInt(s.now().Unix(), 10))
		pipe.ZAdd(ctx, index, goredis.Z{Score: float64(sess.AbsoluteExpiresAt), Member: sid})
		pipe.ExpireNX(ctx, index, absolute)
		pipe.ExpireGT(ctx, index, absolute)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("session write: %w", err)
	}
	return nil
}

// fetch reads the raw record at a session key: domain.ErrNotFound when the key is gone, a wrapped driver error otherwise.
func (s *Store) fetch(ctx context.Context, key string) ([]byte, error) {
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, logging.Diagnostic("redis session read").Wrap(err)
	}
	return raw, nil
}

// decodeRecord is the one decoding of a stored record, shared by Get and Update: a live session, *session.TerminatedError
// for a tombstone, or an error for anything that is not a record.
func decodeRecord(raw []byte) (*session.Session, error) {
	var rec record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("session decode: %w", err)
	}
	if rec.TerminatedAt != 0 {
		return nil, rec.terminatedError()
	}
	return &rec.Session, nil
}

func (s *Store) Get(ctx context.Context, sid string) (*session.Session, error) {
	values, err := readSessionScript.Run(ctx, s.rdb, []string{keyPrefix + sid}, revokedSubjectPrefix).Slice()
	if errors.Is(err, goredis.Nil) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, logging.Diagnostic("redis session read").Wrap(err)
	}
	record, err := decodeRecord([]byte(values[0].(string)))
	if err != nil {
		return nil, err
	}
	expiry := values[1].(int64)
	if expiry <= 0 {
		return nil, fmt.Errorf("session has no expiry")
	}
	record.ValidUntil = time.UnixMilli(expiry).UTC()
	if absolute := time.Unix(record.AbsoluteExpiresAt, 0).UTC(); absolute.Before(record.ValidUntil) {
		record.ValidUntil = absolute
	}
	return record, nil
}

// swapScript replaces a record only while it is still, byte for byte, the one Update read and decoded.
var swapScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
return 1
`)

// updateAttempts bounds retries when a session record changes before an atomic write.
const updateAttempts = 4

var errUpdateContended error = logging.Diagnostic("the session changed under every update attempt")

// Update replaces a live session and never creates one: a session that expired (domain.ErrNotFound) or was torn down
// (*session.TerminatedError) stays gone, and a record that does not decode is left as it is, so a request that raced a
// logout cannot undo it. It is a compare-and-swap on the bytes it decoded: if Destroy or another Update got in between,
// the swap does nothing and Update reads again, so Destroy wins whichever order they reach the server.
func (s *Store) Update(ctx context.Context, sid string, sess *session.Session) error {
	return s.update(ctx, sid, func(current *session.Session) {
		activityAt := max(current.LastExtendedAt, sess.LastExtendedAt)
		*current = *sess
		current.LastExtendedAt = activityAt
	})
}

func (s *Store) Renew(ctx context.Context, sessionKey string, activityAt int64) error {
	return s.update(ctx, sessionKey, func(current *session.Session) {
		current.LastExtendedAt = max(current.LastExtendedAt, activityAt)
	})
}

func (s *Store) update(ctx context.Context, sessionKey string, change func(*session.Session)) error {
	key := keyPrefix + sessionKey
	for range updateAttempts {
		current, err := s.fetch(ctx, key)
		if err != nil {
			return err
		}
		sess, err := decodeRecord(current)
		if err != nil {
			return err
		}
		change(sess)
		replacement, err := (payload{sess}).MarshalBinary()
		if err != nil {
			return logging.Diagnostic("redis session update").Wrap(err)
		}
		swapped, err := swapScript.Run(ctx, s.rdb, []string{key}, current, replacement, s.ttl(sess).Milliseconds()).Int()
		if err != nil {
			return logging.Diagnostic("redis session update").Wrap(err)
		}
		if swapped == 1 {
			return nil
		}
	}
	return logging.Diagnostic("redis session update").Wrap(errUpdateContended)
}

// Destroy replaces the record with a tombstone so concurrent tabs read an
// explicit termination (contract §3/§5) rather than falling to anonymous.
func (s *Store) Destroy(ctx context.Context, sid string, reason string) error {
	payload, err := json.Marshal(record{
		TerminatedAt:     s.now().Unix(),
		TerminatedReason: reason,
	})
	if err != nil {
		return fmt.Errorf("tombstone marshal: %w", err)
	}
	if err := s.rdb.Set(ctx, keyPrefix+sid, payload, tombstoneTTL).Err(); err != nil {
		return fmt.Errorf("session destroy: %w", err)
	}
	if err := s.rdb.Del(ctx, instancesKey(sid)).Err(); err != nil {
		return fmt.Errorf("session destroy instances: %w", err)
	}
	return nil
}
