package collab

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/alkem-io/server-go/internal/app"
)

type Sessions struct {
	PublicBase string
	TTL        time.Duration
	Signer     app.CollabTokenSigner
}

func (s *Sessions) EditorURL(ctx context.Context, state app.DocumentSessionState) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	base, err := url.Parse(s.PublicBase)
	if err != nil || base.Host == "" || base.Scheme != "https" && base.Scheme != "http" || base.User != nil {
		return "", fmt.Errorf("collab editor is not configured")
	}
	return base.JoinPath(state.ID.String()).String(), nil
}

func (s *Sessions) Mint(ctx context.Context, state app.DocumentSessionState, identity app.ActingIdentity, now time.Time) (app.DocumentSessionResult, error) {
	if s.TTL < time.Second || s.Signer == nil {
		return app.DocumentSessionResult{}, fmt.Errorf("collab session signer is not configured")
	}
	role := "view"
	operation := app.FileOperationRead
	if state.Editable && state.FormatWritable {
		role = "edit"
		operation = app.FileOperationUpdateContent
	}
	room := app.CollabRoom{Mode: "single", Reason: "MULTI_USER_NOT_ENTITLED"}
	if state.MultiUser {
		room = app.CollabRoom{Mode: "multi"}
	}
	token, err := s.Signer.SignCollab(ctx, app.CollabClaims{Requester: identity.Requester, Effective: identity.Effective, Document: state.ID, Role: role,
		Operation: operation, OperationResource: state.ID, Room: room}, now)
	return app.DocumentSessionResult{Kind: "COLLAB", Token: token, ExpiresAt: now.Add(s.TTL).Truncate(time.Second)}, err
}
