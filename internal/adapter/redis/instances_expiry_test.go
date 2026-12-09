package redis

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/session"
)

func TestInstanceAdmissionKeepsExactExpiryAcrossClockTick(t *testing.T) {
	const resident = 10000
	for _, trial := range []struct {
		name     string
		limit    int
		existing bool
		want     session.InstanceAdmission
	}{
		{"admitted", resident + 1, false, session.InstanceAdmitted},
		{"at limit", resident, false, session.InstanceAtLimit},
		{"activity refresh", resident, true, session.InstanceAdmitted},
	} {
		t.Run(trial.name, func(t *testing.T) {
			store, _, raw, sid := instanceFixture(t)
			clock, err := raw.Time(t.Context()).Result()
			require.NoError(t, err)
			fields := make([]any, 0, 2*resident)
			instance := uuid.New()
			for i := range resident {
				id := uuid.New()
				lastSeen := clock.UnixMilli()
				if i == 0 && trial.existing {
					id = instance
					lastSeen -= time.Hour.Milliseconds()/4 + 1000
				}
				fields = append(fields, id.String(), lastSeen)
			}
			require.NoError(t, raw.HSet(t.Context(), instancesKey(sid), fields...).Err())
			reader := instanceExpiryMonitor(t.Context(), t, raw.Options().Addr)
			requireInstanceResult(t, store, sid, instance, trial.limit, time.Hour, trial.want)
			var readAt, writeAt int64
			for writeAt == 0 {
				line, err := reader.ReadString('\n')
				require.NoError(t, err)
				if !strings.Contains(line, " lua] ") {
					continue
				}
				if strings.Contains(line, `"PTTL" "`+keyPrefix+sid+`"`) || strings.Contains(line, `"PEXPIRETIME" "`+keyPrefix+sid+`"`) {
					readAt = instanceMonitorMillis(t, line)
				}
				if strings.Contains(line, `"PEXPIRE" "`+instancesKey(sid)+`"`) || strings.Contains(line, `"PEXPIREAT" "`+instancesKey(sid)+`"`) {
					writeAt = instanceMonitorMillis(t, line)
				}
			}
			require.Positive(t, readAt)
			require.Greater(t, writeAt, readAt, "the real metadata traversal must cross a Redis millisecond boundary")
			t.Logf("Redis expiry read_ms=%d write_ms=%d crossed_ms=%d", readAt, writeAt, writeAt-readAt)
			requireSameInstanceExpiry(t, raw, sid)
		})
	}
}

func instanceExpiryMonitor(ctx context.Context, t *testing.T, address string) *bufio.Reader {
	t.Helper()
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	require.NoError(t, connection.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = connection.Write([]byte("MONITOR\r\n"))
	require.NoError(t, err)
	reader := bufio.NewReader(connection)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "+OK\r\n", line)
	return reader
}

func instanceMonitorMillis(t *testing.T, line string) int64 {
	t.Helper()
	timestamp, _, ok := strings.Cut(line, " ")
	require.True(t, ok)
	seconds, micros, ok := strings.Cut(strings.TrimPrefix(timestamp, "+"), ".")
	require.True(t, ok)
	whole, err := strconv.ParseInt(seconds, 10, 64)
	require.NoError(t, err)
	fraction, err := strconv.ParseInt(micros, 10, 64)
	require.NoError(t, err)
	return whole*1000 + fraction/1000
}
