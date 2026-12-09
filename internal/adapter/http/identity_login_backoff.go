package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

func LoginBackoffReset(backoff app.LoginBackoff, logger *zap.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hook struct {
			Identity uuid.UUID `json:"identity_id"`
			Email    string    `json:"email"`
			ClientIP string    `json:"client_ip"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if err := json.NewDecoder(r.Body).Decode(&hook); err != nil {
			logger.Warn("Kratos login reset payload refused", zap.Error(err))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ip, _ := netip.ParseAddr(strings.TrimSpace(hook.ClientIP))
		if err := backoff.Reset(app.WithServiceCaller(r.Context()), hook.Email, ip); err != nil {
			logger.Warn("Kratos login counter reset unavailable", zap.String("identityID", hook.Identity.String()), zap.Error(err))
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func LoginBackoffProxy(backoff app.LoginBackoff, provider http.Handler, logger *zap.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			provider.ServeHTTP(w, r)
			return
		}
		ip := app.ClientIPFrom(r.Context())
		r.Header.Del("True-Client-Ip")
		if ip.IsValid() {
			r.Header.Set("True-Client-Ip", ip.String())
		}
		reader := http.MaxBytesReader(w, r.Body, 1<<20)
		body, err := io.ReadAll(reader)
		_ = reader.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
				return
			}
			logger.Warn("login backoff could not read request body", zap.Error(err))
			provider.ServeHTTP(w, r)
			return
		}
		lockout, err := backoff.Check(r.Context(), loginIdentifier(body, r.Header.Get("Content-Type")), ip)
		if err != nil {
			logger.Warn("login backoff store unavailable", zap.Error(err))
		}
		if lockout != nil {
			writeLoginLockout(w, r, *lockout)
			return
		}
		r.ContentLength = int64(len(body))
		provider.ServeHTTP(w, r)
	})
}

func loginIdentifier(body []byte, mediaType string) string {
	if strings.Contains(mediaType, "application/x-www-form-urlencoded") {
		if values, err := url.ParseQuery(string(body)); err == nil && values.Get("identifier") != "" {
			return values.Get("identifier")
		}
	}
	var decoded struct {
		Identifier string `json:"identifier"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return ""
	}
	return decoded.Identifier
}

func writeLoginLockout(w http.ResponseWriter, r *http.Request, lockout app.LoginLockout) {
	id := logging.ErrorID(w, "LOGIN_LOCKOUT")
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		location := "/login?lockout=true&retry_after=" + strconv.FormatInt(lockout.RetryAfterSeconds, 10)
		http.Redirect(w, r, location, http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
		"code": http.StatusTooManyRequests, "status": http.StatusText(http.StatusTooManyRequests),
		"reason": lockout.Reason, "message": lockout.Message, "errorId": id,
	}})
}
