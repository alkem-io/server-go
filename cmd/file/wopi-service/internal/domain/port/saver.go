package port

import "context"

type saverKey struct{}

// WithSaver binds the actor a WOPI save is made for, the token's actor the save re-check admitted, so the content replace can
// renew a draft only for its creator.
func WithSaver(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, saverKey{}, actor)
}

func SaverFrom(ctx context.Context) (string, bool) {
	actor, ok := ctx.Value(saverKey{}).(string)
	return actor, ok
}
