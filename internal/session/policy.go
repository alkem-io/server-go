package session

import "time"

type Policy struct {
	GuestIdleTTL     time.Duration
	GuestAbsoluteTTL time.Duration
	Freshness        time.Duration
}
