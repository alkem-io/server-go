package matrixclient

import (
	"net"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const (
	tokenOpenID    = "matrix-openid"
	openIDTokenTTL = 5 * time.Minute
)

type openIDClaims struct {
	Subject uuid.UUID `json:"sub"`
	Issuer  string    `json:"iss"`
	Expires int64     `json:"exp"`
}

func (c CallProtocol) PublicRoutes(r chi.Router, ids MatrixIDs) {
	if c.LiveKitServiceURL == "" {
		return
	}
	server := ids.Server
	if _, _, err := net.SplitHostPort(server); err != nil {
		server += ":443"
	}
	r.Get("/.well-known/matrix/server", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"m.server": server})
	})
	r.Get("/_matrix/federation/v1/openid/userinfo", func(w http.ResponseWriter, r *http.Request) {
		c.verifyOpenID(w, r, ids)
	})
}

func (c CallProtocol) issueOpenID(w http.ResponseWriter, r *http.Request, ids MatrixIDs) {
	ctx, sess, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	subject, err := ids.ParseUser(PathParam(r, "userId"))
	if err != nil || subject != sess.ActorID || subject != app.ActorFrom(ctx).Requester {
		WriteError(w, Forbidden("Matrix OpenID tokens are for the signed-in user"))
		return
	}
	token, err := c.Tokens.seal(tokenOpenID, openIDClaims{
		Subject: subject, Issuer: ids.Server, Expires: time.Now().Add(openIDTokenTTL).Unix(),
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	WriteJSON(w, http.StatusOK, map[string]any{
		"access_token": token, "token_type": "Bearer", "matrix_server_name": ids.Server,
		"expires_in": int(openIDTokenTTL / time.Second),
	})
}

func (c CallProtocol) verifyOpenID(w http.ResponseWriter, r *http.Request, ids MatrixIDs) {
	w.Header().Set("Cache-Control", "no-store")
	tokens := r.URL.Query()["access_token"]
	if len(tokens) == 0 || len(tokens) == 1 && tokens[0] == "" {
		WriteError(w, MissingToken())
		return
	}
	var claims openIDClaims
	if len(tokens) != 1 || c.Tokens.open(tokens[0], tokenOpenID, &claims) != nil ||
		claims.Issuer != ids.Server || claims.Subject == uuid.Nil || time.Now().Unix() >= claims.Expires {
		WriteError(w, &Error{Status: http.StatusUnauthorized, Code: "M_UNKNOWN_TOKEN", Message: "unknown OpenID token"})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{"sub": ids.User(claims.Subject)})
}
