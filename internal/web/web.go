// Package web serves the OpenDoom companion website (doom.openpak.org).
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openpak/open-doom/internal/auth"
	"github.com/openpak/open-doom/internal/store"
	"github.com/openpak/open-doom/internal/wad"
)

//go:embed static/* templates/*
var assets embed.FS

// Store is the database interface required by the web portal.
type Store interface {
	Ping(ctx context.Context) error
	Stats(ctx context.Context) (store.SiteStats, error)
	ListMods(ctx context.Context, f store.ModFilter) ([]store.Mod, int, error)
	GetMod(ctx context.Context, id int64, viewerAccountID string) (store.Mod, error)
	ListSubscribedMods(ctx context.Context, accountID string, limit, offset int) ([]store.Mod, int, error)
	CreateMod(ctx context.Context, m store.Mod) (store.Mod, error)
	SetPref(ctx context.Context, accountID string, modID int64, subscribed, bookmarked, liked *bool) (store.UserPref, error)
	IncrementDownload(ctx context.Context, modID int64) error
	CreateReport(ctx context.Context, modID int64, reporterAccountID, reason, details string) error
	ListReports(ctx context.Context, status string) ([]store.Report, error)
	ResolveReport(ctx context.Context, reportID int64, action string) error
	SetModHidden(ctx context.Context, modID int64, hidden bool) error
	DeleteMod(ctx context.Context, modID int64, authorAccountID string, isMod bool) (store.Mod, error)
}

// Config configures the OpenDoom web server.
type Config struct {
	Store        Store
	Auth         *auth.Auth
	DataDir      string
	PublicURL    string
	WebsiteURL   string
	OpenVerseURL string
	CSRFSecret   string
	ModeratorIDs []string
	Log          *slog.Logger
}

// Server renders OpenDoom HTML pages and handles community WAD uploads and actions.
type Server struct {
	cfg   Config
	mods  map[string]bool
	tmpls map[string]*template.Template
	log   *slog.Logger
}

// New constructs the OpenDoom web server.
func New(cfg Config) (*Server, error) {
	if cfg.WebsiteURL == "" {
		cfg.WebsiteURL = "https://openpak.org"
	}
	if cfg.OpenVerseURL == "" {
		cfg.OpenVerseURL = "https://verse.openpak.org/communities/9783110252271912300"
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	mods := make(map[string]bool, len(cfg.ModeratorIDs))
	for _, id := range cfg.ModeratorIDs {
		if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
			mods[id] = true
		}
	}

	funcs := template.FuncMap{
		"catLabel": store.CategoryLabel,
		"fmtBytes": formatBytes,
		"fmtDate": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.UTC().Format("Jan 2, 2006")
		},
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
	}

	pages := []string{"home", "browse", "mod", "upload", "library", "creator", "reports", "error"}
	tmpls := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		tmpls[p] = t
	}

	return &Server{
		cfg:   cfg,
		mods:  mods,
		tmpls: tmpls,
		log:   cfg.Log,
	}, nil
}

// Handler returns the web HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	staticFS, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /{$}", s.handleHome)
	mux.HandleFunc("GET /mods", s.handleBrowse)
	mux.HandleFunc("GET /mods/{id}", s.handleModDetail)
	mux.HandleFunc("GET /mods/{id}/download", s.handleModDownload)
	mux.HandleFunc("POST /mods/{id}/subscribe", s.handleSubscribe)
	mux.HandleFunc("POST /mods/{id}/like", s.handleLike)
	mux.HandleFunc("POST /mods/{id}/report", s.handleReport)
	mux.HandleFunc("POST /mods/{id}/delete", s.handleDeleteMod)
	mux.HandleFunc("GET /media/{id}", s.handleMedia)
	mux.HandleFunc("GET /upload", s.handleUploadForm)
	mux.HandleFunc("POST /upload", s.handleUploadPost)
	mux.HandleFunc("GET /library", s.handleLibrary)
	mux.HandleFunc("GET /creators/{name}", s.handleCreator)
	mux.HandleFunc("GET /admin/reports", s.handleReports)
	mux.HandleFunc("POST /admin/reports/{id}/resolve", s.handleResolveReport)

	if s.cfg.Auth != nil {
		s.cfg.Auth.Routes(mux, func(w http.ResponseWriter, r *http.Request, status int) {
			s.renderError(w, r, status, http.StatusText(status))
		})
	}
	return mux
}

type baseData struct {
	Title        string
	Nav          string
	User         *auth.User
	IsModerator  bool
	SSOEnabled   bool
	WebsiteURL   string
	OpenVerseURL string
	CSRF         string
	Flash        string
	ErrorMsg     string
}

func (s *Server) base(r *http.Request, title, nav string) baseData {
	u := s.cfg.Auth.User(r)
	isMod := u != nil && s.mods[strings.ToLower(u.ID)]
	csrf := ""
	if u != nil {
		csrf = s.csrfToken(u.ID)
	}
	return baseData{
		Title:        title,
		Nav:          nav,
		User:         u,
		IsModerator:  isMod,
		SSOEnabled:   s.cfg.Auth != nil,
		WebsiteURL:   s.cfg.WebsiteURL,
		OpenVerseURL: s.cfg.OpenVerseURL,
		CSRF:         csrf,
		Flash:        r.URL.Query().Get("msg"),
	}
}

func (s *Server) viewerID(r *http.Request) string {
	if u := s.cfg.Auth.User(r); u != nil {
		return strings.ToLower(u.ID)
	}
	return ""
}

func (s *Server) csrfToken(accountID string) string {
	secret := s.cfg.CSRFSecret
	if secret == "" {
		secret = "opendoom-dev-csrf"
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("csrf:" + strings.ToLower(accountID)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) checkCSRF(r *http.Request, accountID string) bool {
	tok := r.FormValue("csrf")
	expected := s.csrfToken(accountID)
	return tok != "" && hmac.Equal([]byte(tok), []byte(expected))
}

func (s *Server) render(w http.ResponseWriter, name string, status int, data any) {
	t, ok := s.tmpls[name]
	if !ok {
		http.Error(w, "template missing", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		s.log.Error("render template", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.render(w, "error", status, struct {
		baseData
		Status  int
		Message string
	}{
		baseData: s.base(r, fmt.Sprintf("%d — OpenDoom", status), ""),
		Status:   status,
		Message:  msg,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.cfg.Store.Ping(r.Context()); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "service": "open-doom"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "open-doom"})
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	viewer := s.viewerID(r)
	stats, _ := s.cfg.Store.Stats(r.Context())
	featured, _, _ := s.cfg.Store.ListMods(r.Context(), store.ModFilter{
		FeaturedOnly:    true,
		Sort:            "popular",
		Limit:           6,
		ViewerAccountID: viewer,
	})
	recent, _, _ := s.cfg.Store.ListMods(r.Context(), store.ModFilter{
		Sort:            "newest",
		Limit:           8,
		ViewerAccountID: viewer,
	})
	s.render(w, "home", http.StatusOK, struct {
		baseData
		Stats    store.SiteStats
		Featured []store.Mod
		Recent   []store.Mod
	}{
		baseData: s.base(r, "OpenDoom — Community Mods for DOOM + DOOM II", "home"),
		Stats:    stats,
		Featured: featured,
		Recent:   recent,
	})
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	viewer := s.viewerID(r)
	q := r.URL.Query()
	query := strings.TrimSpace(q.Get("q"))
	cat := strings.TrimSpace(q.Get("category"))
	sortBy := strings.TrimSpace(q.Get("sort"))
	if sortBy == "" {
		sortBy = "popular"
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	const pageSize = 18
	mods, total, err := s.cfg.Store.ListMods(r.Context(), store.ModFilter{
		Query:           query,
		Category:        cat,
		Sort:            sortBy,
		Limit:           pageSize,
		Offset:          (page - 1) * pageSize,
		ViewerAccountID: viewer,
	})
	if err != nil {
		s.log.Error("browse mods", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Could not load mods right now.")
		return
	}
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages < 1 {
		totalPages = 1
	}
	s.render(w, "browse", http.StatusOK, struct {
		baseData
		Mods       []store.Mod
		Total      int
		Query      string
		Category   string
		Sort       string
		Categories []string
		Page       int
		TotalPages int
	}{
		baseData:   s.base(r, "Browse Mods — OpenDoom", "browse"),
		Mods:       mods,
		Total:      total,
		Query:      query,
		Category:   cat,
		Sort:       sortBy,
		Categories: store.ValidCategories,
		Page:       page,
		TotalPages: totalPages,
	})
}

func (s *Server) handleModDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound, "Mod not found.")
		return
	}
	viewer := s.viewerID(r)
	bd := s.base(r, "Mod — OpenDoom", "browse")
	m, err := s.cfg.Store.GetMod(r.Context(), id, viewer)
	if errors.Is(err, store.ErrNotFound) || (m.Hidden && !bd.IsModerator) {
		s.renderError(w, r, http.StatusNotFound, "Mod not found.")
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not load this mod.")
		return
	}
	bd.Title = m.Name + " — OpenDoom"
	canDelete := bd.IsModerator || (viewer != "" && m.AuthorAccountID != "" && viewer == m.AuthorAccountID)
	s.render(w, "mod", http.StatusOK, struct {
		baseData
		Mod       store.Mod
		CanDelete bool
	}{
		baseData:  bd,
		Mod:       m,
		CanDelete: canDelete,
	})
}

func (s *Server) handleModDownload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	m, err := s.cfg.Store.GetMod(r.Context(), id, "")
	if err != nil || m.Hidden || m.WadPath == "" {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(s.cfg.DataDir, filepath.Clean(m.WadPath))
	if !strings.HasPrefix(full, filepath.Clean(s.cfg.DataDir)+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(full)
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
	_ = s.cfg.Store.IncrementDownload(r.Context(), m.ID)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filepath.Base(m.WadFilename)))
	http.ServeContent(w, r, m.WadFilename, st.ModTime(), f)
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	m, err := s.cfg.Store.GetMod(r.Context(), id, "")
	if err == nil && !m.Hidden && m.CoverPath != "" {
		full := filepath.Join(s.cfg.DataDir, filepath.Clean(m.CoverPath))
		if strings.HasPrefix(full, filepath.Clean(s.cfg.DataDir)+string(filepath.Separator)) {
			if f, err := os.Open(full); err == nil {
				defer f.Close()
				if st, err := f.Stat(); err == nil {
					w.Header().Set("Cache-Control", "public, max-age=86400")
					http.ServeContent(w, r, filepath.Base(full), st.ModTime(), f)
					return
				}
			}
		}
	}
	// Dynamic fallback cover banner SVG
	title := "OpenDoom Mod"
	cat := "Community WAD"
	if err == nil && m.Name != "" {
		title = m.Name
		cat = store.CategoryLabel(m.Category)
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 800 450">
  <defs>
    <linearGradient id="g" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%%" stop-color="#3b0d14"/>
      <stop offset="55%%" stop-color="#190c10"/>
      <stop offset="100%%" stop-color="#0d0809"/>
    </linearGradient>
  </defs>
  <rect width="800" height="450" fill="url(#g)"/>
  <circle cx="670" cy="90" r="170" fill="#e11d48" fill-opacity="0.18"/>
  <circle cx="140" cy="390" r="190" fill="#f97316" fill-opacity="0.14"/>
  <rect x="44" y="44" width="160" height="32" rx="8" fill="#e11d48" fill-opacity="0.25"/>
  <text x="124" y="65" text-anchor="middle" fill="#fda4af" font-family="system-ui,sans-serif" font-size="14" font-weight="700">%s</text>
  <text x="48" y="245" fill="#ffffff" font-family="system-ui,sans-serif" font-size="44" font-weight="800">%s</text>
  <text x="48" y="295" fill="#b8a3a7" font-family="system-ui,sans-serif" font-size="20" font-weight="600">OpenDoom Community Catalog</text>
</svg>`, template.HTMLEscapeString(cat), template.HTMLEscapeString(truncate(title, 28)))
}

func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	u := s.cfg.Auth.User(r)
	if u == nil {
		http.Redirect(w, r, "/auth/login?next="+r.URL.Path, http.StatusSeeOther)
		return
	}
	if !s.checkCSRF(r, u.ID) {
		s.renderError(w, r, http.StatusForbidden, "Invalid form token.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound, "Mod not found.")
		return
	}
	sub := r.FormValue("action") != "unsubscribe"
	if _, err := s.cfg.Store.SetPref(r.Context(), strings.ToLower(u.ID), id, &sub, nil, nil); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not update subscription.")
		return
	}
	msg := "Subscribed! This mod will now appear in your in-game Mods library."
	if !sub {
		msg = "Removed from your subscribed mods."
	}
	http.Redirect(w, r, fmt.Sprintf("/mods/%d?msg=%s", id, urlQueryEscape(msg)), http.StatusSeeOther)
}

func (s *Server) handleLike(w http.ResponseWriter, r *http.Request) {
	u := s.cfg.Auth.User(r)
	if u == nil {
		http.Redirect(w, r, "/auth/login?next="+r.URL.Path, http.StatusSeeOther)
		return
	}
	if !s.checkCSRF(r, u.ID) {
		s.renderError(w, r, http.StatusForbidden, "Invalid form token.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound, "Mod not found.")
		return
	}
	liked := r.FormValue("action") != "unlike"
	if _, err := s.cfg.Store.SetPref(r.Context(), strings.ToLower(u.ID), id, nil, nil, &liked); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not update like.")
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/mods/%d", id), http.StatusSeeOther)
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	u := s.cfg.Auth.User(r)
	if u == nil {
		http.Redirect(w, r, "/auth/login?next="+r.URL.Path, http.StatusSeeOther)
		return
	}
	if !s.checkCSRF(r, u.ID) {
		s.renderError(w, r, http.StatusForbidden, "Invalid form token.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound, "Mod not found.")
		return
	}
	reason := strings.TrimSpace(r.FormValue("reason"))
	if reason == "" {
		reason = "Other"
	}
	details := strings.TrimSpace(r.FormValue("details"))
	if err := s.cfg.Store.CreateReport(r.Context(), id, strings.ToLower(u.ID), reason, details); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not submit report.")
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/mods/%d?msg=%s", id, urlQueryEscape("Report submitted. Thank you for helping keep OpenDoom clean.")), http.StatusSeeOther)
}

func (s *Server) handleDeleteMod(w http.ResponseWriter, r *http.Request) {
	u := s.cfg.Auth.User(r)
	if u == nil {
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return
	}
	if !s.checkCSRF(r, u.ID) {
		s.renderError(w, r, http.StatusForbidden, "Invalid form token.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound, "Mod not found.")
		return
	}
	isMod := s.mods[strings.ToLower(u.ID)]
	deleted, err := s.cfg.Store.DeleteMod(r.Context(), id, strings.ToLower(u.ID), isMod)
	if err != nil {
		s.renderError(w, r, http.StatusForbidden, "You do not have permission to remove this mod.")
		return
	}
	if deleted.WadPath != "" {
		_ = os.Remove(filepath.Join(s.cfg.DataDir, filepath.Clean(deleted.WadPath)))
	}
	if deleted.CoverPath != "" {
		_ = os.Remove(filepath.Join(s.cfg.DataDir, filepath.Clean(deleted.CoverPath)))
	}
	http.Redirect(w, r, "/library?msg="+urlQueryEscape("Mod deleted."), http.StatusSeeOther)
}

func (s *Server) handleUploadForm(w http.ResponseWriter, r *http.Request) {
	bd := s.base(r, "Upload a WAD Mod — OpenDoom", "upload")
	if bd.User == nil {
		http.Redirect(w, r, "/auth/login?next=/upload", http.StatusSeeOther)
		return
	}
	s.render(w, "upload", http.StatusOK, struct {
		baseData
		Categories []string
	}{
		baseData:   bd,
		Categories: store.ValidCategories,
	})
}

func (s *Server) handleUploadPost(w http.ResponseWriter, r *http.Request) {
	bd := s.base(r, "Upload a WAD Mod — OpenDoom", "upload")
	if bd.User == nil {
		http.Redirect(w, r, "/auth/login?next=/upload", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, wad.MaxBytes+8<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		bd.ErrorMsg = "Upload is too large (maximum WAD size is 100 MiB)."
		s.render(w, "upload", http.StatusBadRequest, struct {
			baseData
			Categories []string
		}{baseData: bd, Categories: store.ValidCategories})
		return
	}
	if !s.checkCSRF(r, bd.User.ID) {
		s.renderError(w, r, http.StatusForbidden, "Invalid form token.")
		return
	}

	renderErr := func(msg string) {
		bd.ErrorMsg = msg
		s.render(w, "upload", http.StatusBadRequest, struct {
			baseData
			Categories []string
		}{baseData: bd, Categories: store.ValidCategories})
	}

	name := strings.TrimSpace(r.FormValue("name"))
	if len(name) < 2 || len(name) > 80 {
		renderErr("Mod name must be between 2 and 80 characters.")
		return
	}
	summary := strings.TrimSpace(r.FormValue("summary"))
	description := strings.TrimSpace(r.FormValue("description"))
	if summary == "" {
		summary = truncate(description, 140)
	}
	category := store.NormalizeCategory(r.FormValue("category"))
	version := strings.TrimSpace(r.FormValue("version"))
	if version == "" {
		version = "1.0"
	}
	license := strings.TrimSpace(r.FormValue("license"))
	if license == "" {
		license = "Community"
	}
	releaseNotes := strings.TrimSpace(r.FormValue("release_notes"))

	wadFile, wadHdr, err := r.FormFile("wad")
	if err != nil {
		renderErr("Please choose a .wad file to upload.")
		return
	}
	defer wadFile.Close()
	rawWad, err := io.ReadAll(io.LimitReader(wadFile, wad.MaxBytes+1))
	if err != nil {
		renderErr("Could not read uploaded WAD file.")
		return
	}
	info, err := wad.Inspect(rawWad)
	if err != nil {
		renderErr("Invalid WAD file: " + err.Error())
		return
	}

	slug := store.MakeSlug(name, true)
	wadDir := filepath.Join(s.cfg.DataDir, "wads")
	if err := os.MkdirAll(wadDir, 0o755); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Storage error.")
		return
	}
	wadRel := filepath.ToSlash(filepath.Join("wads", slug+".wad"))
	if err := os.WriteFile(filepath.Join(s.cfg.DataDir, wadRel), rawWad, 0o644); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not save WAD file.")
		return
	}

	coverRel := ""
	if coverFile, _, err := r.FormFile("cover"); err == nil {
		defer coverFile.Close()
		rawCover, err := io.ReadAll(io.LimitReader(coverFile, 4<<20))
		if err == nil && len(rawCover) > 0 {
			ct := http.DetectContentType(rawCover)
			ext := ""
			switch ct {
			case "image/jpeg":
				ext = ".jpg"
			case "image/png":
				ext = ".png"
			case "image/webp":
				ext = ".webp"
			}
			if ext != "" {
				mediaDir := filepath.Join(s.cfg.DataDir, "media")
				if err := os.MkdirAll(mediaDir, 0o755); err == nil {
					coverRel = filepath.ToSlash(filepath.Join("media", slug+ext))
					_ = os.WriteFile(filepath.Join(s.cfg.DataDir, coverRel), rawCover, 0o644)
				}
			}
		}
	}

	wadName := filepath.Base(wadHdr.Filename)
	if !strings.HasSuffix(strings.ToLower(wadName), ".wad") {
		wadName = slug + ".wad"
	}

	created, err := s.cfg.Store.CreateMod(r.Context(), store.Mod{
		Slug:            slug,
		Name:            name,
		Summary:         summary,
		Description:     description,
		AuthorAccountID: strings.ToLower(bd.User.ID),
		AuthorName:      bd.User.Name(),
		Category:        category,
		WadFilename:     wadName,
		WadPath:         wadRel,
		WadType:         info.Type,
		WadSize:         info.Size,
		WadSHA256:       info.SHA256,
		WadSHA1:         info.SHA1,
		WadMD5:          info.MD5,
		LumpCount:       info.LumpCount,
		Maps:            info.Maps,
		CoverPath:       coverRel,
		License:         license,
		Version:         version,
		ReleaseNotes:    releaseNotes,
	})
	if err != nil {
		_ = os.Remove(filepath.Join(s.cfg.DataDir, wadRel))
		if coverRel != "" {
			_ = os.Remove(filepath.Join(s.cfg.DataDir, coverRel))
		}
		s.log.Error("create mod", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Could not publish mod.")
		return
	}

	http.Redirect(w, r, fmt.Sprintf("/mods/%d?msg=%s", created.ID, urlQueryEscape("Your mod is now live on OpenDoom and playable in-game!")), http.StatusSeeOther)
}

func (s *Server) handleLibrary(w http.ResponseWriter, r *http.Request) {
	bd := s.base(r, "My Library — OpenDoom", "library")
	if bd.User == nil {
		http.Redirect(w, r, "/auth/login?next=/library", http.StatusSeeOther)
		return
	}
	acc := strings.ToLower(bd.User.ID)
	subscribed, _, _ := s.cfg.Store.ListSubscribedMods(r.Context(), acc, 100, 0)
	authored, _, _ := s.cfg.Store.ListMods(r.Context(), store.ModFilter{
		AuthorAccountID: acc,
		Sort:            "newest",
		Limit:           100,
		ViewerAccountID: acc,
	})
	s.render(w, "library", http.StatusOK, struct {
		baseData
		Subscribed []store.Mod
		Authored   []store.Mod
	}{
		baseData:   bd,
		Subscribed: subscribed,
		Authored:   authored,
	})
}

func (s *Server) handleCreator(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	viewer := s.viewerID(r)
	mods, total, err := s.cfg.Store.ListMods(r.Context(), store.ModFilter{
		AuthorName:      name,
		Sort:            "newest",
		Limit:           50,
		ViewerAccountID: viewer,
	})
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not load creator page.")
		return
	}
	s.render(w, "creator", http.StatusOK, struct {
		baseData
		CreatorName string
		Mods        []store.Mod
		Total       int
	}{
		baseData:    s.base(r, name+" — OpenDoom", "browse"),
		CreatorName: name,
		Mods:        mods,
		Total:       total,
	})
}

func (s *Server) handleReports(w http.ResponseWriter, r *http.Request) {
	bd := s.base(r, "Moderation Queue — OpenDoom", "reports")
	if !bd.IsModerator {
		s.renderError(w, r, http.StatusForbidden, "Moderators only.")
		return
	}
	reports, err := s.cfg.Store.ListReports(r.Context(), "open")
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not load reports.")
		return
	}
	s.render(w, "reports", http.StatusOK, struct {
		baseData
		Reports []store.Report
	}{
		baseData: bd,
		Reports:  reports,
	})
}

func (s *Server) handleResolveReport(w http.ResponseWriter, r *http.Request) {
	u := s.cfg.Auth.User(r)
	if u == nil || !s.mods[strings.ToLower(u.ID)] {
		s.renderError(w, r, http.StatusForbidden, "Moderators only.")
		return
	}
	if !s.checkCSRF(r, u.ID) {
		s.renderError(w, r, http.StatusForbidden, "Invalid form token.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound, "Report not found.")
		return
	}
	action := r.FormValue("action")
	if action != "hide" {
		action = "dismiss"
	}
	if err := s.cfg.Store.ResolveReport(r.Context(), id, action); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Could not resolve report.")
		return
	}
	http.Redirect(w, r, "/admin/reports?msg="+urlQueryEscape("Report updated."), http.StatusSeeOther)
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func truncate(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max-1]) + "…"
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else if c == ' ' {
			b.WriteByte('+')
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
