// Package erase serves account erasure (DELETE /internal/accounts/{account_id}/data)
// authenticated by Authorization: Bearer ACCOUNT_ERASE_KEY on an unexposed internal listener.
package erase

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
)

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Eraser removes all OpenDoom records tied to an OpenPak account.
type Eraser interface {
	EraseAccount(ctx context.Context, accountID string) (int, error)
}

// Service exposes the account erasure handler.
type Service struct {
	Store Eraser
	Key   string
	Log   *slog.Logger
}

// Handler serves internal erasure requests.
func (s *Service) Handler() http.Handler {
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	m := http.NewServeMux()
	m.HandleFunc("DELETE /internal/accounts/{account_id}/data", func(w http.ResponseWriter, r *http.Request) {
		if s.Key == "" {
			reply(w, http.StatusServiceUnavailable, map[string]any{"error": "erase disabled"})
			return
		}
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") || subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(h, "Bearer ")), []byte(s.Key)) != 1 {
			reply(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		id := r.PathValue("account_id")
		if !uuidRE.MatchString(id) {
			reply(w, http.StatusBadRequest, map[string]any{"error": "bad account id"})
			return
		}
		n, err := s.Store.EraseAccount(r.Context(), strings.ToLower(id))
		if err != nil {
			log.Warn("erase failed", "err", err)
			reply(w, http.StatusBadGateway, map[string]any{"error": "erase failed"})
			return
		}
		log.Info("account erased", "account", strings.ToLower(id), "rows", n, "service", "open-doom")
		reply(w, http.StatusOK, map[string]any{"service": "open-doom", "rows": n})
	})
	return m
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
