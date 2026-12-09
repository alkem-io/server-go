package redis

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/alkem-io/server-go/internal/logging"
)

const revokedSubjectPrefix = "alkemio:revoked-session-subject:"

func subjectSessionsKey(subject uuid.UUID) string {
	return "alkemio:session-subject:" + subject.String()
}

// Read the record, its absolute Redis expiry and its subject's erasure state
// in one round trip. The subject check also covers records created before indexing.
var readSessionScript = goredis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if not raw then return false end
local ok, session = pcall(cjson.decode, raw)
if ok and type(session) == 'table' and type(session.sub) == 'string' then
  raw = redis.call('GET', ARGV[1] .. session.sub) or raw
end
return {raw, redis.call('PEXPIRETIME', KEYS[1])}
`)

// RevokeSubjectSessions ends all browser sessions of an irreversibly erased identity.
func RevokeSubjectSessions(ctx context.Context, redis *goredis.Client, subject uuid.UUID, absoluteTTL time.Duration) error {
	tombstone, err := json.Marshal(record{TerminatedAt: time.Now().Unix(), TerminatedReason: "account_deleted"})
	if err != nil {
		return err
	}
	index := subjectSessionsKey(subject)
	pipe := redis.TxPipeline()
	pipe.Set(ctx, revokedSubjectPrefix+subject.String(), tombstone, absoluteTTL)
	sessions := pipe.ZRange(ctx, index, 0, -1)
	if _, err := pipe.Exec(ctx); err != nil {
		return logging.Diagnostic("mark browser session subject revoked and load its index").Wrap(err)
	}
	cleanup := redis.TxPipeline()
	members := make([]any, 0, len(sessions.Val()))
	for _, sid := range sessions.Val() {
		cleanup.SetXX(ctx, keyPrefix+sid, tombstone, tombstoneTTL)
		cleanup.Del(ctx, instancesKey(sid))
		members = append(members, sid)
	}
	if len(members) != 0 {
		cleanup.ZRem(ctx, index, members...)
	}
	_, err = cleanup.Exec(ctx)
	return logging.Diagnostic("clear indexed browser sessions and client instances").Wrap(err)
}
