package redis

import (
	"context"
	"fmt"
	"net/netip"

	goredis "github.com/redis/go-redis/v9"

	"github.com/alkem-io/server-go/internal/app"
)

type LoginBackoffCounters struct{ client *goredis.Client }

func NewLoginBackoffCounters(client *goredis.Client) *LoginBackoffCounters {
	return &LoginBackoffCounters{client: client}
}

var incrementLoginCounters = goredis.NewScript(`
local counters = {}
for _, key in ipairs(KEYS) do
  local count = redis.call('INCR', key)
  if count == 1 then redis.call('EXPIRE', key, 120) end
  counters[#counters + 1] = count
  counters[#counters + 1] = redis.call('TTL', key)
end
return counters
`)

func loginCounterKeys(identifier string, ip netip.Addr) []string {
	keys := make([]string, 0, 2)
	if identifier != "" {
		keys = append(keys, "login_backoff:id:"+identifier)
	}
	if ip.IsValid() {
		keys = append(keys, "login_backoff:ip:"+ip.Unmap().String())
	}
	return keys
}

func (c *LoginBackoffCounters) Increment(ctx context.Context, identifier string, ip netip.Addr) (app.LoginAttemptCounter, app.LoginAttemptCounter, error) {
	keys := loginCounterKeys(identifier, ip)
	var id, address app.LoginAttemptCounter
	if len(keys) == 0 {
		return id, address, nil
	}
	values, err := incrementLoginCounters.Run(ctx, c.client, keys).Int64Slice()
	if err != nil {
		return id, address, fmt.Errorf("increment login counters: %w", err)
	}
	if len(values) != 2*len(keys) {
		return id, address, fmt.Errorf("login counter reply has %d values for %d keys", len(values), len(keys))
	}
	if identifier != "" {
		id = app.LoginAttemptCounter{Count: values[0], RemainingSeconds: values[1]}
		values = values[2:]
	}
	if ip.IsValid() {
		address = app.LoginAttemptCounter{Count: values[0], RemainingSeconds: values[1]}
	}
	return id, address, nil
}

func (c *LoginBackoffCounters) Reset(ctx context.Context, identifier string, ip netip.Addr) error {
	keys := loginCounterKeys(identifier, ip)
	if len(keys) == 0 {
		return nil
	}
	return c.client.Del(ctx, keys...).Err()
}
