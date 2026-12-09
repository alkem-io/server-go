package redis

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/alkem-io/server-go/internal/session"
)

func instancesKey(sid string) string { return keyPrefix + sid + ":instances" }

func (s *Store) ReleaseInstance(ctx context.Context, sid string, instance uuid.UUID) error {
	return s.rdb.HDel(ctx, instancesKey(sid), instance.String()).Err()
}

var admitInstanceScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
local expires = redis.call('PEXPIRETIME', KEYS[1])
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
if expires <= now then return redis.error_reply('session instance admission requires a positive session TTL') end
local idle = tonumber(ARGV[4])
local entries = redis.call('HGETALL', KEYS[2])
for i = 1, #entries, 2 do
  if tonumber(entries[i + 1]) <= now - idle then redis.call('HDEL', KEYS[2], entries[i]) end
end
local previous = redis.call('HGET', KEYS[2], ARGV[2])
if previous then
  if now - tonumber(previous) >= idle / 4 then redis.call('HSET', KEYS[2], ARGV[2], now) end
elseif redis.call('HLEN', KEYS[2]) < tonumber(ARGV[3]) then
  redis.call('HSET', KEYS[2], ARGV[2], now)
else
  redis.call('PEXPIREAT', KEYS[2], expires)
  return 2
end
redis.call('PEXPIREAT', KEYS[2], expires)
return 1
`)

func (s *Store) AdmitInstance(ctx context.Context, sid string, instance uuid.UUID, maxDevices int, idleWindow time.Duration) (session.InstanceAdmission, error) {
	for range updateAttempts {
		current, err := s.fetch(ctx, keyPrefix+sid)
		if err != nil {
			return 0, err
		}
		if _, err := decodeRecord(current); err != nil {
			return 0, err
		}
		// Multi-key script: needs single-node Redis or a common {sid} hash tag under Cluster.
		result, err := admitInstanceScript.Run(ctx, s.rdb, []string{keyPrefix + sid, instancesKey(sid)}, current, instance.String(), maxDevices, float64(idleWindow)/float64(time.Millisecond)).Int()
		if err != nil {
			return 0, fmt.Errorf("session instance admission: %w", err)
		}
		switch result {
		case 0:
			continue
		case 1:
			return session.InstanceAdmitted, nil
		default:
			return session.InstanceAtLimit, nil
		}
	}
	return 0, fmt.Errorf("session instance admission: %w", errUpdateContended)
}
