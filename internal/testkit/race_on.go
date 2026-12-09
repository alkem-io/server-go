//go:build race

package testkit

// raceEnabled: the race detector multiplies wall time, so a wall budget is reported, never enforced, under -race.
const raceEnabled = true
