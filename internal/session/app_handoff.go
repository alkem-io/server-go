package session

import "context"

type AppHandoff struct {
	Bundle    Session `json:"bundle"`
	Challenge string  `json:"app_challenge"`
	ReturnTo  string  `json:"returnTo"`
}

type AppHandoffStore interface {
	Put(ctx context.Context, handoff AppHandoff) (string, error)
	Take(ctx context.Context, code string) (AppHandoff, error)
}
