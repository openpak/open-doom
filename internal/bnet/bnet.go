// Package bnet implements the in-game Bethesda.net BDK v2 and UGC Mods v2 HTTP
// API backed by OpenDoom's PostgreSQL catalog and WAD file store.
//
// Console players authenticate automatically using their OpenPak Switch NSA
// identity token via nx-baas — no separate Bethesda.net account is required.
package bnet

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openpak/open-doom/internal/identity"
	"github.com/openpak/open-doom/internal/store"
)

// Store is the subset of OpenDoom's store needed by the in-game Mods API.
type Store interface {
	ListMods(ctx context.Context, f store.ModFilter) ([]store.Mod, int, error)
	GetMod(ctx context.Context, id int64, viewerAccountID string) (store.Mod, error)
	GetModsByIDs(ctx context.Context, ids []int64, viewerAccountID string) ([]store.Mod, error)
	ListSubscribedMods(ctx context.Context, accountID string, limit, offset int) ([]store.Mod, int, error)
	SetPref(ctx context.Context, accountID string, modID int64, subscribed, bookmarked, liked *bool) (store.UserPref, error)
	IncrementDownload(ctx context.Context, modID int64) error
	CreateReport(ctx context.Context, modID int64, reporterAccountID, reason, details string) error
	SaveBnetSession(ctx context.Context, sess store.BnetSession) error
	GetBnetSession(ctx context.Context, sessionID string) (store.BnetSession, error)
	GetBnetSessionByToken(ctx context.Context, token string) (store.BnetSession, error)
}

// IdentityVerifier validates Switch NSA JWTs with nx-baas.
type IdentityVerifier interface {
	VerifyNSA(ctx context.Context, token string) (identity.Identity, error)
}

// Config configures the BDK v2 / UGC Mods v2 handler.
type Config struct {
	Store         Store
	Identity      IdentityVerifier
	DataDir       string
	FallbackCover func(category string) []byte
	Log           *slog.Logger
}

// Service serves in-game Bethesda.net BDK v2 and UGC Mods v2 requests.
type Service struct {
	store         Store
	id            IdentityVerifier
	dataDir       string
	fallbackCover func(category string) []byte
	log           *slog.Logger
}

// New constructs a BDK v2 service.
func New(cfg Config) *Service {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		store:         cfg.Store,
		id:            cfg.Identity,
		dataDir:       cfg.DataDir,
		fallbackCover: cfg.FallbackCover,
		log:           log,
	}
}

// IsBnetHost reports whether the HTTP Host header targets a Bethesda.net Mods host.
func IsBnetHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if i := strings.IndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	return h == "api.bethesda.net" || h == "ugcmods.bethesda.net" ||
		strings.HasSuffix(h, ".bethesda.net")
}

// IsBnetPath reports whether the request path belongs to the in-game BDK v2 API.
func IsBnetPath(path string) bool {
	return strings.HasPrefix(path, "/beam/") ||
		strings.HasPrefix(path, "/session/") ||
		strings.HasPrefix(path, "/starcore/") ||
		strings.HasPrefix(path, "/log/") ||
		strings.HasPrefix(path, "/ugcmods/") ||
		strings.HasPrefix(path, "/accounts/") ||
		strings.HasPrefix(path, "/legal_documents/") ||
		strings.HasPrefix(path, "/notification/") ||
		strings.HasPrefix(path, "/bnet-files/") ||
		strings.HasPrefix(path, "/bnet-media/") ||
		strings.HasPrefix(path, "/image/") ||
		path == "/external-login" ||
		path == "/create-quick-account" ||
		path == "/upgrade-token"
}

// Handler returns the HTTP handler for BDK v2 + UGC Mods v2 traffic.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		host := r.Host
		if xf := r.Header.Get("X-Forwarded-Host"); xf != "" {
			host = xf
		}
		s.log.Info("bnet request",
			"method", r.Method,
			"host", host,
			"path", path,
			"query", r.URL.RawQuery,
		)

		switch {
		// File & cover media downloads
		case strings.HasPrefix(path, "/bnet-files/"):
			s.handleFileDownload(w, r)
			return
		case strings.HasPrefix(path, "/bnet-media/"):
			s.handleMediaDownload(w, r)
			return
		case strings.HasPrefix(path, "/image/"):
			s.handleImageProxy(w, r)
			return

		// Starcore service status & BDK telemetry logs
		case path == "/starcore/status":
			w.Header().Set("X-Geo-Country", "US")
			w.Header().Set("X-Geo-Country-Alpha-2", "US")
			writePlatformOK(w, map[string]any{
				"status":  "OK",
				"country": "US",
			})
			return
		case strings.HasPrefix(path, "/log/"):
			writePlatformOK(w, map[string]any{"accepted": true})
			return

		// Legal documents
		case strings.HasSuffix(path, "/legal_documents/required"):
			writePlatformOK(w, []any{})
			return
		case strings.HasSuffix(path, "/legal_documents/accept"):
			writeJSON(w, http.StatusOK, map[string]any{
				"accepted": true,
				"platform": map[string]any{
					"code":     2000,
					"message":  "success",
					"response": map[string]any{"accepted": true},
				},
			})
			return

		// Notification system list
		case strings.HasPrefix(path, "/notification/"):
			writeJSON(w, http.StatusOK, map[string]any{
				"response": []any{},
				"platform": map[string]any{
					"code":     2000,
					"message":  "success",
					"response": []any{},
				},
			})
			return

		// GeoLocation
		case strings.Contains(path, "geolocation") || strings.Contains(path, "/geo"):
			w.Header().Set("X-Geo-Country", "US")
			w.Header().Set("X-Geo-Country-Alpha-2", "US")
			writePlatformOK(w, map[string]any{
				"country":      "US",
				"country_code": "US",
				"region":       "NA",
			})
			return

		// Auth & Account flows
		case strings.HasSuffix(path, "/external-login") ||
			strings.HasSuffix(path, "/create-quick-account") ||
			strings.HasSuffix(path, "/token-login") ||
			strings.HasSuffix(path, "/login") ||
			strings.HasSuffix(path, "/get-login-token") ||
			strings.HasSuffix(path, "/upgrade-token") ||
			strings.HasSuffix(path, "/refresh-session") ||
			strings.HasSuffix(path, "/session") ||
			strings.HasSuffix(path, "/link"):
			s.handleAuth(w, r)
			return

		case strings.HasSuffix(path, "/accounts/v2/me") || strings.HasSuffix(path, "/accounts/me"):
			s.handleAccountMe(w, r)
			return

		// UGC Mods v2 API
		case strings.HasPrefix(path, "/ugcmods/v2/curated"):
			s.handleCurated(w, r)
			return
		case path == "/ugcmods/v2/content/subscribe" || path == "/ugcmods/v2/content/subscribe/":
			s.handleListSubscribed(w, r)
			return
		case path == "/ugcmods/v2/content/me" || path == "/ugcmods/v2/content/me/":
			s.handleListAuthored(w, r)
			return
		case path == "/ugcmods/v2/content" || path == "/ugcmods/v2/content/":
			s.handleSearchContent(w, r)
			return
		case strings.HasPrefix(path, "/ugcmods/v2/content/"):
			s.handleContentSubpath(w, r)
			return
		case strings.HasPrefix(path, "/ugcmods/v2/stats"):
			writePlatformOK(w, map[string]any{"recorded": true})
			return
		}

		s.log.Warn("bnet unhandled path", "method", r.Method, "path", path)
		writePlatformOK(w, map[string]any{})
	})
}

func (s *Service) handleAuth(w http.ResponseWriter, r *http.Request) {
	body := readJSONMap(r)

	// Log top-level keys only (never secret token values) for diagnostics.
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	s.log.Info("bnet auth request", "path", r.URL.Path, "keys", keys)

	// Try to resume an existing session if a token or session header is present.
	if sess, ok := s.resolveSession(r, body); ok {
		writePlatformOK(w, authResponsePayload(sess))
		return
	}

	// Look for a Switch NSA JWT token recursively across the JSON body.
	nsaToken := findJWT(body)

	accountID := ""
	displayName := "Marine"
	var switchPID int64

	if nsaToken != "" && s.id != nil {
		id, err := s.id.VerifyNSA(r.Context(), nsaToken)
		if err == nil && id.AccountID != "" {
			accountID = strings.ToLower(id.AccountID)
			switchPID = int64(id.PID)
			if strings.TrimSpace(id.Nickname) != "" {
				displayName = strings.TrimSpace(id.Nickname)
			}
			s.log.Info("bnet nsa verified", "account_id", accountID, "pid", switchPID, "nickname", displayName)
		} else if err != nil {
			s.log.Warn("bnet nsa verify failed, falling back to guest session", "err", err)
		}
	}

	if accountID == "" {
		if u, ok := body["username"].(string); ok && strings.TrimSpace(u) != "" {
			displayName = strings.TrimSpace(u)
		}
		seed := nsaToken
		if seed == "" {
			seed = r.Header.Get("X-Client-API-Key") + ":" + r.RemoteAddr + ":" + randomHex(8)
		}
		sum := sha256.Sum256([]byte("opendoom-guest:" + seed))
		accountID = "guest-" + hex.EncodeToString(sum[:12])
	}

	sess := store.BnetSession{
		SessionID:   randomHex(24),
		LoginToken:  randomHex(24),
		AccountID:   accountID,
		SwitchPID:   switchPID,
		DisplayName: displayName,
		BUID:        accountBUID(accountID),
		CreatedAt:   time.Now().UTC(),
		ExpiresAt:   time.Now().UTC().Add(30 * 24 * time.Hour),
	}
	if err := s.store.SaveBnetSession(r.Context(), sess); err != nil {
		s.log.Error("save bnet session", "err", err)
	}
	writePlatformOK(w, authResponsePayload(sess))
}

// authResponsePayload matches BDK v2 ConvertInternalAuthResult + ConvertExternalAccountInfo.
func authResponsePayload(sess store.BnetSession) map[string]any {
	extID := sess.BUID
	if sess.SwitchPID > 0 {
		extID = strconv.FormatInt(sess.SwitchPID, 10)
	}
	return map[string]any{
		"session_token":     sess.SessionID,
		"session_id":        sess.SessionID,
		"token":             sess.SessionID,
		"bnet_login_token":  sess.LoginToken,
		"application_id":    "doom",
		"buid":              sess.BUID,
		"master_account_id": sess.BUID,
		"username":          sess.DisplayName,
		"time_to_expire":    86400,
		"time_to_refresh":   43200,
		"session_type":      "full",
		"external_account": map[string]any{
			"external_platform":     "NINTENDONSA",
			"external_username":     sess.DisplayName,
			"external_account_id":   extID,
			"external_secondary_id": "",
		},
	}
}

// handleAccountMe matches BDK v2 AccountInfoRequest + ConvertInfoResult.
func (s *Service) handleAccountMe(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.resolveSession(r, nil)
	if !ok {
		sess = store.BnetSession{
			AccountID:   "guest",
			DisplayName: "Marine",
			BUID:        accountBUID("guest"),
			CreatedAt:   time.Now().UTC(),
		}
	}
	created := sess.CreatedAt.UTC().Format(time.RFC3339)
	accountObj := map[string]any{
		"id":                 sess.BUID,
		"buid":               sess.BUID,
		"username":           sess.DisplayName,
		"login_username":     sess.DisplayName,
		"email_address":      "player@openpak.org",
		"country":            "US",
		"account_state":      "IDENTIFIED",
		"mfa_enabled":        false,
		"generated_username": false,
		"verified":           true,
		"limited":            false,
		"created":            created,
		"updated":            created,
		"status": map[string]any{
			"account_type":            "full",
			"missing_legal_documents": []any{},
		},
		"authentications": []any{},
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account": accountObj,
		"platform": map[string]any{
			"code":     2000,
			"message":  "success",
			"response": accountObj,
		},
	})
}

// handleCurated matches BDK v2 ConvertGetCuratedListResponse + ConvertCuratedListContentData.
func (s *Service) handleCurated(w http.ResponseWriter, r *http.Request) {
	viewerID := s.viewerAccountID(r)
	featured, _, err := s.store.ListMods(r.Context(), store.ModFilter{
		FeaturedOnly:    true,
		Sort:            "popular",
		Limit:           24,
		ViewerAccountID: viewerID,
	})
	if err != nil {
		s.log.Error("curated list mods", "err", err)
		writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
		return
	}
	if len(featured) == 0 {
		featured, _, _ = s.store.ListMods(r.Context(), store.ModFilter{
			Sort:            "popular",
			Limit:           24,
			ViewerAccountID: viewerID,
		})
	}

	items := make([]map[string]any, 0, len(featured))
	for _, m := range featured {
		items = append(items, map[string]any{
			"data": s.formatContent(m, viewerID),
		})
	}

	curatedID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/ugcmods/v2/curated"), "/")
	if curatedID == "" {
		curatedID = "featured"
	}

	writePlatformOK(w, map[string]any{
		"id":                 curatedID,
		"name":               "Featured Mods",
		"description":        "Hand-picked open-license DOOM campaigns and deathmatch arenas on OpenDoom.",
		"product":            "DOOM",
		"used_by":            "DOOM",
		"hardware_platforms": []string{"NINTENDOSWITCH", "WINDOWS"},
		"custom_data":        map[string]any{},
		"content":            items,
		"collection":         []any{},
		"bundle":             []any{},
	})
}

func (s *Service) handleSearchContent(w http.ResponseWriter, r *http.Request) {
	viewerID := s.viewerAccountID(r)
	q := r.URL.Query()

	if rawIDs := q["content_ids"]; len(rawIDs) > 0 {
		var ids []int64
		for _, part := range rawIDs {
			for _, tok := range strings.Split(part, ",") {
				if id, err := strconv.ParseInt(strings.TrimSpace(tok), 10, 64); err == nil && id > 0 {
					ids = append(ids, id)
				}
			}
		}
		if len(ids) > 0 {
			mods, err := s.store.GetModsByIDs(r.Context(), ids, viewerID)
			if err != nil {
				writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
				return
			}
			s.writeContentList(w, mods, len(mods), 1, len(mods), viewerID)
			return
		}
	}

	page := parseIntQuery(q.Get("page"), 1)
	if page < 1 {
		page = 1
	}
	pageSize := parseIntQuery(q.Get("number_results"), parseIntQuery(q.Get("size"), parseIntQuery(q.Get("page_size"), parseIntQuery(q.Get("limit"), 24))))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 24
	}
	offset := (page - 1) * pageSize

	searchText := firstNonEmpty(q.Get("text"), q.Get("q"), q.Get("search"), q.Get("query"))
	cat := firstNonEmpty(q.Get("category"), q.Get("categories"))
	sortParam := firstNonEmpty(q.Get("sort"), q.Get("order_by"), "popular")

	mods, total, err := s.store.ListMods(r.Context(), store.ModFilter{
		Query:           searchText,
		Category:        cat,
		Sort:            sortParam,
		Limit:           pageSize,
		Offset:          offset,
		ViewerAccountID: viewerID,
	})
	if err != nil {
		s.log.Error("search mods", "err", err)
		writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
		return
	}
	s.writeContentList(w, mods, total, page, pageSize, viewerID)
}

func (s *Service) handleListSubscribed(w http.ResponseWriter, r *http.Request) {
	viewerID := s.viewerAccountID(r)
	q := r.URL.Query()
	page := parseIntQuery(q.Get("page"), 1)
	if page < 1 {
		page = 1
	}
	pageSize := parseIntQuery(q.Get("number_results"), parseIntQuery(q.Get("size"), parseIntQuery(q.Get("page_size"), 50)))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 50
	}
	mods, total, err := s.store.ListSubscribedMods(r.Context(), viewerID, pageSize, (page-1)*pageSize)
	if err != nil {
		s.log.Error("list subscribed", "err", err)
		writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
		return
	}
	s.writeContentList(w, mods, total, page, pageSize, viewerID)
}

func (s *Service) handleListAuthored(w http.ResponseWriter, r *http.Request) {
	viewerID := s.viewerAccountID(r)
	if viewerID == "" || strings.HasPrefix(viewerID, "guest-") {
		s.writeContentList(w, nil, 0, 1, 24, viewerID)
		return
	}
	mods, total, err := s.store.ListMods(r.Context(), store.ModFilter{
		AuthorAccountID: viewerID,
		Sort:            "newest",
		Limit:           50,
		ViewerAccountID: viewerID,
	})
	if err != nil {
		writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
		return
	}
	s.writeContentList(w, mods, total, 1, 50, viewerID)
}

func (s *Service) handleContentSubpath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/ugcmods/v2/content/")
	rest = strings.Trim(rest, "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writePlatformErr(w, http.StatusNotFound, 4040, "content not found")
		return
	}
	modID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || modID <= 0 {
		writePlatformErr(w, http.StatusNotFound, 4040, "content not found")
		return
	}

	if len(parts) == 1 {
		viewerID := s.viewerAccountID(r)
		m, err := s.store.GetMod(r.Context(), modID, viewerID)
		if errors.Is(err, store.ErrNotFound) || m.Hidden {
			writePlatformErr(w, http.StatusNotFound, 4040, "content not found")
			return
		}
		if err != nil {
			writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
			return
		}
		writePlatformOK(w, s.formatContent(m, viewerID))
		return
	}

	switch parts[1] {
	case "preference", "preferences":
		s.handlePreference(w, r, modID)
	case "reports", "report":
		s.handleReport(w, r, modID)
	default:
		writePlatformOK(w, map[string]any{})
	}
}

func (s *Service) handlePreference(w http.ResponseWriter, r *http.Request, modID int64) {
	viewerID := s.viewerAccountID(r)
	if viewerID == "" {
		viewerID = "guest-anonymous"
	}
	body := readJSONMap(r)

	var sub, book, liked *bool
	if v, ok := body["subscribed"].(bool); ok {
		sub = &v
	} else if v, ok := body["subscribe"].(bool); ok {
		sub = &v
	}
	if v, ok := body["bookmarked"].(bool); ok {
		book = &v
	} else if v, ok := body["bookmark"].(bool); ok {
		book = &v
	}
	if v, ok := body["liked"].(bool); ok {
		liked = &v
	} else if v, ok := body["like"].(bool); ok {
		liked = &v
	}
	if r.Method == http.MethodDelete && sub == nil {
		f := false
		sub = &f
	}
	if (r.Method == http.MethodPost || r.Method == http.MethodPut) && sub == nil && book == nil && liked == nil {
		t := true
		sub = &t
	}

	pref, err := s.store.SetPref(r.Context(), viewerID, modID, sub, book, liked)
	if errors.Is(err, store.ErrNotFound) {
		writePlatformErr(w, http.StatusNotFound, 4040, "content not found")
		return
	}
	if err != nil {
		s.log.Error("update preference", "err", err)
		writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
		return
	}
	writePlatformOK(w, map[string]any{
		"content_id": strconv.FormatInt(modID, 10),
		"subscribed": pref.Subscribed,
		"bookmarked": pref.Bookmarked,
		"liked":      pref.Liked,
	})
}

func (s *Service) handleReport(w http.ResponseWriter, r *http.Request, modID int64) {
	viewerID := s.viewerAccountID(r)
	body := readJSONMap(r)
	reason, _ := body["reason"].(string)
	if reason == "" {
		reason = "IN_GAME_REPORT"
	}
	details, _ := body["description"].(string)
	if details == "" {
		details, _ = body["details"].(string)
	}
	if err := s.store.CreateReport(r.Context(), modID, viewerID, reason, details); err != nil {
		s.log.Error("create report", "err", err)
		writePlatformErr(w, http.StatusInternalServerError, 5000, "internal error")
		return
	}
	writePlatformOK(w, map[string]any{"reported": true})
}

func (s *Service) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/bnet-files/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 {
		http.NotFound(w, r)
		return
	}
	modID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || modID <= 0 {
		http.NotFound(w, r)
		return
	}
	m, err := s.store.GetMod(r.Context(), modID, "")
	if err != nil || m.Hidden || m.WadPath == "" {
		http.NotFound(w, r)
		return
	}
	fullPath := filepath.Join(s.dataDir, filepath.Clean(m.WadPath))
	if !strings.HasPrefix(fullPath, filepath.Clean(s.dataDir)+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(fullPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rng := r.Header.Get("Range")
	if r.Method == http.MethodGet && (rng == "" || strings.HasPrefix(rng, "bytes=0-")) {
		_ = s.store.IncrementDownload(r.Context(), m.ID)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, m.WadMD5))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filepath.Base(m.WadFilename)))
	http.ServeContent(w, r, m.WadFilename, st.ModTime(), f)
}

func (s *Service) handleMediaDownload(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/bnet-media/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 {
		http.NotFound(w, r)
		return
	}
	modID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || modID <= 0 {
		http.NotFound(w, r)
		return
	}
	m, err := s.store.GetMod(r.Context(), modID, "")
	if err != nil || m.Hidden {
		http.NotFound(w, r)
		return
	}
	if m.CoverPath != "" {
		fullPath := filepath.Join(s.dataDir, filepath.Clean(m.CoverPath))
		if strings.HasPrefix(fullPath, filepath.Clean(s.dataDir)+string(filepath.Separator)) {
			if f, err := os.Open(fullPath); err == nil {
				defer f.Close()
				if st, err := f.Stat(); err == nil {
					http.ServeContent(w, r, filepath.Base(fullPath), st.ModTime(), f)
					return
				}
			}
		}
	}
	// Serve the bespoke illustrated category fallback JPEG (or procedural fallback) when a mod has no uploaded cover.
	var buf []byte
	if s.fallbackCover != nil {
		buf = s.fallbackCover(m.Category)
	}
	if len(buf) == 0 {
		buf = renderFallbackCoverJPEG(m.ID)
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf)
}

// handleImageProxy decodes BDK v2's AWS Serverless Image Handler path
// (/image/<base64({"bucket":..., "key":"bnet-media/<id>/...", ...})>) and serves the mod cover.
func (s *Service) handleImageProxy(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/image/"))
	raw = strings.Trim(raw, "/")
	var decoded []byte
	var err error
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err = enc.DecodeString(raw); err == nil {
			break
		}
	}
	if err != nil || len(decoded) == 0 {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(decoded, &req); err != nil {
		http.NotFound(w, r)
		return
	}
	key := strings.TrimPrefix(strings.TrimSpace(req.Key), "/")
	key = strings.TrimPrefix(key, "bnet-media/")
	parts := strings.Split(key, "/")
	if len(parts) == 0 {
		http.NotFound(w, r)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/bnet-media/" + parts[0] + "/cover.jpg"
	s.handleMediaDownload(w, r2)
}

func renderFallbackCoverJPEG(seed int64) []byte {
	const w, h = 640, 360
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	accentR := uint8(160 + (seed*37)%80)
	accentG := uint8(24 + (seed*19)%40)
	accentB := uint8(28 + (seed*29)%35)
	for y := 0; y < h; y++ {
		ty := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			tx := float64(x) / float64(w)
			// Diagonal crimson-steel gradient with subtle border frame.
			r := uint8(18 + float64(accentR)*(1.0-ty*0.65)*(0.35+tx*0.65))
			g := uint8(10 + float64(accentG)*(1.0-ty*0.7)*(0.25+tx*0.5))
			b := uint8(14 + float64(accentB)*(1.0-ty*0.5))
			if x < 6 || x >= w-6 || y < 6 || y >= h-6 {
				r, g, b = 180, 32, 48
			}
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var out bytes.Buffer
	_ = jpeg.Encode(&out, img, &jpeg.Options{Quality: 82})
	return out.Bytes()
}

// writeContentList matches BDK v2 ConvertListContentResponse + ConvertPageInfo.
func (s *Service) writeContentList(w http.ResponseWriter, mods []store.Mod, total, page, pageSize int, viewerID string) {
	items := make([]map[string]any, 0, len(mods))
	for _, m := range mods {
		items = append(items, s.formatContent(m, viewerID))
	}
	from := (page - 1) * pageSize
	if from < 0 {
		from = 0
	}
	to := from + len(items)
	writePlatformOK(w, map[string]any{
		"data":  items,
		"from":  from,
		"to":    to,
		"total": total,
		"page":  page,
		"size":  len(items),
	})
}

// formatContent matches BDK v2 ConvertContent / ConvertListContent / ConvertContentBase.
func (s *Service) formatContent(m store.Mod, viewerID string) map[string]any {
	idStr := strconv.FormatInt(m.ID, 10)
	verID := idStr + "-v1"
	authorBUID := accountBUID(firstNonEmpty(m.AuthorAccountID, m.AuthorName))
	ctime := m.CreatedAt.UTC().Unix()
	utime := m.UpdatedAt.UTC().Unix()
	if ctime <= 0 {
		ctime = time.Now().UTC().Unix()
	}
	if utime <= 0 {
		utime = ctime
	}

	downloadURL := fmt.Sprintf("https://api.bethesda.net/bnet-files/%d/%s", m.ID, m.WadFilename)
	slotObj := map[string]any{
		"size":         m.WadSize,
		"etag":         m.WadMD5,
		"ctime":        ctime,
		"download_url": downloadURL,
	}
	releaseObj := map[string]any{
		"note_id":      "1",
		"version_name": m.Version,
		"version_id":   verID,
		"ctime":        ctime,
		"client": map[string]any{
			m.WadFilename: slotObj,
		},
		"server": map[string]any{},
	}
	downloads := []any{
		map[string]any{
			"hardware_platform": "NINTENDOSWITCH",
			"published":         []any{releaseObj},
			"unpublished":       []any{},
		},
		map[string]any{
			"hardware_platform": "WINDOWS",
			"published":         []any{releaseObj},
			"unpublished":       []any{},
		},
	}

	coverFile := "cover.jpg"
	coverType := "image/jpeg"
	if m.CoverPath != "" {
		coverFile = filepath.Base(m.CoverPath)
		if strings.HasSuffix(strings.ToLower(coverFile), ".png") {
			coverType = "image/png"
		}
	}
	previewObj := map[string]any{
		"media_id":       idStr + "-preview",
		"classification": "CLASSIFICATION_PREVIEW_IMAGE",
		"s3bucket":       "api.bethesda.net",
		"s3key":          fmt.Sprintf("bnet-media/%d/%s", m.ID, coverFile),
		"filename":       coverFile,
		"file_type":      coverType,
		"width":          640,
		"height":         360,
		"order":          0,
		"draft_deleted":  false,
	}
	coverObj := map[string]any{
		"media_id":       idStr + "-cover",
		"classification": "CLASSIFICATION_COVER_IMAGE",
		"s3bucket":       "api.bethesda.net",
		"s3key":          fmt.Sprintf("bnet-media/%d/%s", m.ID, coverFile),
		"filename":       coverFile,
		"file_type":      coverType,
		"width":          640,
		"height":         360,
		"order":          0,
		"draft_deleted":  false,
	}

	releaseNotes := []any{
		map[string]any{
			"hardware_platform": "NINTENDOSWITCH",
			"release_notes": []any{
				map[string]any{
					"note_id":      "1",
					"note":         firstNonEmpty(m.ReleaseNotes, "Initial release on OpenDoom."),
					"version_name": m.Version,
					"published":    true,
					"language":     "en",
					"ctime":        ctime,
					"utime":        utime,
				},
			},
		},
	}

	statsTotals := map[string]any{
		"bookmarks":  m.Subscribers,
		"downloads":  m.Downloads,
		"enableds":   m.Subscribers,
		"likes":      m.Likes,
		"subscribes": m.Subscribers,
		"views":      m.Downloads + m.Subscribers + 1,
		"rating":     m.Likes,
	}

	isAuthor := viewerID != "" && m.AuthorAccountID != "" && viewerID == m.AuthorAccountID

	out := map[string]any{
		"content_id":           idStr,
		"default_locale":       "en",
		"supported_locales":    []string{"en"},
		"product":              "DOOM",
		"title":                m.Name,
		"description":          firstNonEmpty(m.Description, m.Summary),
		"overview":             firstNonEmpty(m.Summary, m.Description),
		"content_type":         "MOD",
		"custom_data":          map[string]any{},
		"author_displayname":   m.AuthorName,
		"author_price":         0,
		"author_buid":          authorBUID,
		"updated_buid":         authorBUID,
		"published_buid":       authorBUID,
		"deleted_buid":         "",
		"ctime":                ctime,
		"utime":                utime,
		"ptime":                ctime,
		"dtime":                0,
		"achievement_friendly": true,
		"beta":                 false,
		"deleted":              false,
		"maintenance":          false,
		"moderated":            false,
		"published":            true,
		"restricted":           false,
		"is_author":            isAuthor,
		"editable":             isAuthor,
		"marketplace":          false,
		"review_revision":      false,
		"user_reported":        false,
		"author_verified":      m.AuthorOfficial,
		"author_official":      m.AuthorOfficial,
		"liked":                m.ViewerLiked,
		"subscribed":           m.ViewerSubscribed,
		"bookmarked":           m.ViewerBookmarked,
		"hardware_platforms":   []string{"NINTENDOSWITCH", "WINDOWS"},
		"categories":           []string{store.CategoryLabel(m.Category)},
		"required_dlc":         []any{},
		"required_mods":        []any{},
		"moderation_state":     "MODERATION_STATE_APPROVED",
		"status":               "STATUS_SUCCESS",
		"error_info":           "",
		"catalog_info":         []any{},
		"preview_image":        previewObj,
		"cover_image":          coverObj,
		"stats": map[string]any{
			"totals":    statsTotals,
			"platforms": map[string]any{"NINTENDOSWITCH": statsTotals},
		},
		"screenshot_images": []any{},
		"videos":            []any{},
		"download":          downloads,
		"release_notes":     releaseNotes,
	}
	return out
}

func (s *Service) viewerAccountID(r *http.Request) string {
	sess, ok := s.resolveSession(r, nil)
	if !ok {
		return ""
	}
	return sess.AccountID
}

func (s *Service) resolveSession(r *http.Request, body map[string]any) (store.BnetSession, bool) {
	candidates := []string{}
	for _, h := range []string{"X-Session-Token", "X-Access-Token", "X-Session-Id", "X-Bnet-Session", "Authorization"} {
		v := strings.TrimSpace(r.Header.Get(h))
		if v == "" {
			continue
		}
		v = strings.TrimPrefix(v, "Bearer ")
		v = strings.TrimPrefix(v, "Token ")
		v = strings.TrimSpace(v)
		if v != "" {
			candidates = append(candidates, v)
		}
	}
	if body != nil {
		for _, k := range []string{"session_token", "session_id", "bnet_login_token", "login_token"} {
			if v, ok := body[k].(string); ok && strings.TrimSpace(v) != "" {
				candidates = append(candidates, strings.TrimSpace(v))
			}
		}
	}
	for _, tok := range candidates {
		if sess, err := s.store.GetBnetSession(r.Context(), tok); err == nil {
			return sess, true
		}
		if sess, err := s.store.GetBnetSessionByToken(r.Context(), tok); err == nil {
			return sess, true
		}
	}
	return store.BnetSession{}, false
}

func findJWT(v any) string {
	switch x := v.(type) {
	case string:
		if strings.Count(x, ".") == 2 && len(x) > 40 {
			return x
		}
	case map[string]any:
		for _, val := range x {
			if tok := findJWT(val); tok != "" {
				return tok
			}
		}
	case []any:
		for _, item := range x {
			if tok := findJWT(item); tok != "" {
				return tok
			}
		}
	}
	return ""
}

func writePlatformOK(w http.ResponseWriter, resp any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"platform": map[string]any{
			"code":     2000,
			"message":  "success",
			"response": resp,
		},
	})
}

func writePlatformErr(w http.ResponseWriter, status, code int, msg string) {
	writeJSON(w, status, map[string]any{
		"platform": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSONMap(r *http.Request) map[string]any {
	out := map[string]any{}
	if r.Body == nil {
		return out
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(b) == 0 {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func accountBUID(seed string) string {
	sum := sha256.Sum256([]byte("opendoom-buid:" + seed))
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func parseIntQuery(raw string, def int) int {
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
