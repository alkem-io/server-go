package logging

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestResolverWallExcludesOverlappingDBAndEncoding(t *testing.T) {
	start := time.Now()
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	resolution := timingSpan{at(0), at(35)}
	excluded := []timingSpan{{at(18), at(24)}, {at(-1), at(4)}, {at(5), at(20)}, {at(30), at(45)}}
	require.Equal(t, 7*time.Millisecond, resolverWall(resolution, excluded))
}
