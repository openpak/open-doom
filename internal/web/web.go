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

//go:embed static templates/*.html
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
		"coverVer": func(m store.Mod) string {
			return fmt.Sprintf("4-%d", m.UpdatedAt.Unix())
		},
		"fmtBytes": formatBytes,
		"num":      formatNum,
		"initial":  firstInitial,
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
	Desc         string
	Nav          string
	Path         string
	Asset        string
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
		Desc:         "Browse, subscribe to, and share community WAD mods for DOOM + DOOM II on OpenPak.",
		Nav:          nav,
		Path:         r.URL.Path,
		Asset:        "5",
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

// CategoryCard holds display metadata for a visual category tile on the homepage.
type CategoryCard struct {
	Slug    string
	Label   string
	Tagline string
	Image   string
	Count   int64
}

var categoryTaglines = map[string]string{
	"singleplayer": "Classic solo campaigns & episodes",
	"coop":         "Maps tuned for online co-op play",
	"deathmatch":   "Fast arenas for head-to-head battles",
	"megawad":      "Full 32-level adventures & TCs",
	"gameplay":     "Fresh weapons, balance & mechanics",
	"visual":       "Textures, palettes & soundtracks",
}

// CategoryFallbackJPEG returns the embedded JPEG diorama artwork for a category,
// used by the in-game Switch client when a mod has no uploaded custom cover.
func CategoryFallbackJPEG(cat string) []byte {
	slug := store.NormalizeCategory(cat)
	b, err := assets.ReadFile("static/categories/" + slug + ".jpg")
	if err != nil {
		b, _ = assets.ReadFile("static/categories/singleplayer.jpg")
	}
	return b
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
	allMods, _, _ := s.cfg.Store.ListMods(r.Context(), store.ModFilter{
		Sort:  "newest",
		Limit: 1000,
	})
	counts := make(map[string]int64, len(store.ValidCategories))
	for _, m := range allMods {
		counts[store.NormalizeCategory(m.Category)]++
	}
	bd := s.base(r, "OpenDoom · Community Mods for DOOM + DOOM II", "home")
	catCards := make([]CategoryCard, 0, len(store.ValidCategories))
	for _, slug := range store.ValidCategories {
		catCards = append(catCards, CategoryCard{
			Slug:    slug,
			Label:   store.CategoryLabel(slug),
			Tagline: categoryTaglines[slug],
			Image:   fmt.Sprintf("/static/categories/%s.webp?v=%s", slug, bd.Asset),
			Count:   counts[slug],
		})
	}
	s.render(w, "home", http.StatusOK, struct {
		baseData
		Stats         store.SiteStats
		Featured      []store.Mod
		Recent        []store.Mod
		Categories    []string
		CategoryCards []CategoryCard
	}{
		baseData:      bd,
		Stats:         stats,
		Featured:      featured,
		Recent:        recent,
		Categories:    store.ValidCategories,
		CategoryCards: catCards,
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
					cc := "public, max-age=300, must-revalidate"
					if r.URL.Query().Get("v") != "" {
						cc = "public, max-age=86400"
					}
					w.Header().Set("Cache-Control", cc)
					http.ServeContent(w, r, filepath.Base(full), st.ModTime(), f)
					return
				}
			}
		}
	}
	// Serve bespoke illustrated category diorama WebP cover when no custom cover was uploaded.
	catSlug := "singleplayer"
	if err == nil && m.Category != "" {
		catSlug = store.NormalizeCategory(m.Category)
	}
	if data, readErr := assets.ReadFile("static/categories/" + catSlug + ".webp"); readErr == nil {
		w.Header().Set("Content-Type", "image/webp")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(data)
		return
	}
	// Dynamic fallback cover banner SVG
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = io.WriteString(w, renderFallbackCover(m, err == nil && m.Name != ""))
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

func formatNum(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func firstInitial(s string) string {
	for _, r := range strings.TrimSpace(s) {
		return strings.ToUpper(string(r))
	}
	return "?"
}

func wrapLines(s string, maxChars, maxLines int) []string {
	words := strings.Fields(strings.TrimSpace(s))
	if len(words) == 0 {
		return []string{"OpenDoom Mod"}
	}
	var lines []string
	cur := ""
	for _, w := range words {
		if cur == "" {
			cur = w
			continue
		}
		if len([]rune(cur))+1+len([]rune(w)) <= maxChars {
			cur += " " + w
			continue
		}
		lines = append(lines, cur)
		cur = w
		if len(lines) == maxLines-1 {
			break
		}
	}
	if cur != "" && len(lines) < maxLines {
		lines = append(lines, cur)
	}
	// If words remain beyond maxLines, truncate the final line nicely.
	joined := strings.Join(lines, " ")
	if len([]rune(joined)) < len([]rune(strings.Join(words, " "))) {
		last := len(lines) - 1
		lines[last] = truncate(lines[last], maxChars)
	}
	for i := range lines {
		lines[i] = truncate(lines[i], maxChars)
	}
	return lines
}

func renderFallbackCover(m store.Mod, hasMod bool) string {
	title := "OpenDoom Mod"
	cat := "Community Mod"
	catSlug := "singleplayer"
	metaParts := []string{}
	seed := int64(7)

	if hasMod {
		title = m.Name
		if m.Category != "" {
			catSlug = m.Category
		}
		cat = store.CategoryLabel(m.Category)
		seed = m.ID*31 + int64(len(m.Name)*17)
		if m.AuthorName != "" {
			metaParts = append(metaParts, "by "+truncate(m.AuthorName, 26))
		}
		if len(m.Maps) > 0 {
			lbl := "Maps"
			if len(m.Maps) == 1 {
				lbl = "Map"
			}
			metaParts = append(metaParts, fmt.Sprintf("%d %s", len(m.Maps), lbl))
		}
		if m.WadSize > 0 {
			metaParts = append(metaParts, formatBytes(m.WadSize))
		}
	}
	meta := "OpenDoom · OpenPak"
	if len(metaParts) > 0 {
		meta = strings.Join(metaParts, " · ")
	}

	// Pick bespoke scenic vector illustration + palette per category.
	var skyTop, skyMid, skyBot, accentA, accentB, pillText, sceneSVG string
	switch catSlug {
	case "megawad":
		// Phobos / Mars Orbital Citadel: ringed planet, volumetric violet-crimson beams, fortress spires.
		skyTop, skyMid, skyBot = "#1a0e2e", "#2d132c", "#120c18"
		accentA, accentB, pillText = "#c084fc", "#f43f5e", "#f3e8ff"
		sceneSVG = `
  <!-- Deep space starfield -->
  <g fill="#f8fafc">
    <circle cx="88" cy="48" r="1.4" opacity=".75"/><circle cx="164" cy="72" r="1" opacity=".55"/>
    <circle cx="240" cy="36" r="1.6" opacity=".8"/><circle cx="348" cy="64" r="1.1" opacity=".6"/>
    <circle cx="436" cy="42" r="1.3" opacity=".7"/><circle cx="520" cy="74" r="1.5" opacity=".8"/>
    <circle cx="718" cy="46" r="1.6" opacity=".85"/><circle cx="754" cy="96" r="1.1" opacity=".55"/>
    <circle cx="642" cy="30" r="1.2" opacity=".65"/><circle cx="48" cy="112" r="1.1" opacity=".5"/>
  </g>
  <!-- Volumetric orbital beams -->
  <polygon points="590,0 710,0 530,360 390,360" fill="url(#beam)" opacity=".28"/>
  <polygon points="460,0 540,0 380,360 280,360" fill="url(#beam2)" opacity=".16"/>
  <!-- Glowing ringed Mars-Phobos planet -->
  <g transform="translate(596 132)">
    <circle r="86" fill="url(#orb)"/>
    <ellipse rx="146" ry="26" transform="rotate(-14)" fill="none" stroke="#f43f5e" stroke-opacity=".55" stroke-width="5"/>
    <ellipse rx="126" ry="20" transform="rotate(-14)" fill="none" stroke="#e9d5ff" stroke-opacity=".5" stroke-width="2"/>
    <circle cx="-112" cy="-42" r="14" fill="#c084fc" fill-opacity=".65"/>
  </g>
  <!-- Distant Martian crags & fortress spires -->
  <path d="M0 296 L72 248 L128 272 L196 226 L266 266 L338 232 L416 260 L504 202 L584 244 L662 190 L744 236 L800 206 L800 450 L0 450 Z" fill="#180f24"/>
  <!-- Citadel silhouette & twin towers -->
  <g fill="#0e0a16" stroke="#c084fc" stroke-opacity=".22" stroke-width="1.2">
    <path d="M468 256 L468 154 L490 132 L512 154 L512 256 Z"/>
    <path d="M532 256 L532 108 L556 78 L580 108 L580 256 Z"/>
    <path d="M604 256 L604 146 L628 126 L652 146 L652 256 Z"/>
    <rect x="444" y="218" width="234" height="62" rx="4"/>
  </g>
  <!-- Glowing reactor windows -->
  <g fill="#fb7185">
    <rect x="484" y="164" width="12" height="28" rx="2" opacity=".9"/>
    <rect x="548" y="120" width="16" height="44" rx="3"/>
    <rect x="622" y="158" width="12" height="26" rx="2" opacity=".85"/>
    <rect x="470" y="232" width="182" height="5" rx="2.5" fill="#c084fc" opacity=".75"/>
  </g>
  <!-- Perspective bridge deck -->
  <path d="M290 450 L492 278 L628 278 L770 450 Z" fill="#120d1d" stroke="#f43f5e" stroke-opacity=".28" stroke-width="1.5"/>
  <path d="M560 278 L528 450" stroke="#f43f5e" stroke-opacity=".45" stroke-width="3" stroke-dasharray="14 10"/>
  <!-- Rising ember motes -->
  <g fill="#fda4af" opacity=".85">
    <circle cx="496" cy="216" r="2.2"/><circle cx="578" cy="186" r="2.6"/><circle cx="642" cy="210" r="2"/>
    <circle cx="430" cy="260" r="1.8"/><circle cx="690" cy="252" r="2.4"/>
  </g>`

	case "coop":
		// Twin Vanguard Portal Breach: emerald-teal gateway, twin converging beams, steel catwalk & warp ring.
		skyTop, skyMid, skyBot = "#082026", "#0d3538", "#07141d"
		accentA, accentB, pillText = "#34d399", "#53d3c4", "#d1fae5"
		sceneSVG = `
  <!-- Overhead bunker framing -->
  <path d="M0 0 H800 V72 L706 132 H94 L0 72 Z" fill="#071820" stroke="#53d3c4" stroke-opacity=".24" stroke-width="1.5"/>
  <rect x="210" y="24" width="140" height="8" rx="4" fill="#53d3c4" fill-opacity=".6"/>
  <rect x="450" y="24" width="140" height="8" rx="4" fill="#34d399" fill-opacity=".6"/>
  <!-- Portal glow & concentric warp gate -->
  <g transform="translate(566 210)">
    <circle r="136" fill="url(#orb)" opacity=".85"/>
    <circle r="104" fill="none" stroke="#53d3c4" stroke-opacity=".55" stroke-width="3"/>
    <circle r="84" fill="none" stroke="#34d399" stroke-opacity=".45" stroke-width="2" stroke-dasharray="12 8"/>
    <circle r="58" fill="#062926" stroke="#a7f3d0" stroke-opacity=".75" stroke-width="2.5"/>
    <circle r="34" fill="#53d3c4" fill-opacity=".26"/>
  </g>
  <!-- Converging twin vanguard spotlight beams -->
  <polygon points="442,350 548,205 586,205 504,350" fill="url(#beam)" opacity=".36"/>
  <polygon points="628,350 548,205 586,205 692,350" fill="url(#beam2)" opacity=".36"/>
  <!-- Steel floor platform & perspective guide lines -->
  <path d="M0 324 L180 284 H620 L800 324 V450 H0 Z" fill="#081a23" stroke="#53d3c4" stroke-opacity=".24" stroke-width="1.5"/>
  <g stroke="#53d3c4" stroke-opacity=".22" stroke-width="1.5">
    <path d="M260 284 L120 450M400 284 V450M540 284 L680 450"/>
  </g>
  <!-- Twin armored vanguard helmets on pedestals -->
  <g transform="translate(454 228)">
    <ellipse cx="42" cy="96" rx="42" ry="9" fill="#34d399" fill-opacity=".35"/>
    <path fill="#102b36" stroke="#53d3c4" stroke-width="2" d="M42 12 L68 24 L74 52 L62 78 L42 86 L22 78 L10 52 L16 24 Z"/>
    <path fill="#07141d" d="M20 41 L42 35 L64 41 L60 55 L42 59 L24 55 Z"/>
    <path fill="#53d3c4" d="M24 44 L40 41 V53 L27 52 Z M60 44 L44 41 V53 L57 52 Z"/>
  </g>
  <g transform="translate(598 228)">
    <ellipse cx="42" cy="96" rx="42" ry="9" fill="#53d3c4" fill-opacity=".35"/>
    <path fill="#102b36" stroke="#34d399" stroke-width="2" d="M42 12 L68 24 L74 52 L62 78 L42 86 L22 78 L10 52 L16 24 Z"/>
    <path fill="#07141d" d="M20 41 L42 35 L64 41 L60 55 L42 59 L24 55 Z"/>
    <path fill="#34d399" d="M24 44 L40 41 V53 L27 52 Z M60 44 L44 41 V53 L57 52 Z"/>
  </g>`

	case "deathmatch":
		// Colosseum Laser Arena: industrial molten-orange pillars, glowing jump-pad rings, overhead floodlights.
		skyTop, skyMid, skyBot = "#26100a", "#38160c", "#140908"
		accentA, accentB, pillText = "#fb923c", "#f59e0b", "#ffedd5"
		sceneSVG = `
  <!-- Arena floodlight cones -->
  <polygon points="180,0 260,0 440,340 280,340" fill="url(#beam)" opacity=".26"/>
  <polygon points="620,0 700,0 560,340 400,340" fill="url(#beam2)" opacity=".3"/>
  <!-- Industrial arena pillars -->
  <g fill="#190c0a" stroke="#fb923c" stroke-opacity=".28" stroke-width="1.5">
    <rect x="44" y="0" width="54" height="310"/>
    <rect x="702" y="0" width="54" height="310"/>
    <rect x="166" y="42" width="38" height="248"/>
    <rect x="606" y="42" width="38" height="248"/>
  </g>
  <!-- Molten plasma strips in pillars -->
  <g fill="#f97316">
    <rect x="66" y="34" width="10" height="220" rx="5" opacity=".75"/>
    <rect x="724" y="34" width="10" height="220" rx="5" opacity=".75"/>
    <rect x="181" y="72" width="8" height="176" rx="4" opacity=".6"/>
    <rect x="621" y="72" width="8" height="176" rx="4" opacity=".6"/>
  </g>
  <!-- Arena deck & glowing jump-pad rings -->
  <path d="M0 300 L150 266 H650 L800 300 V450 H0 Z" fill="#130a09" stroke="#fb923c" stroke-opacity=".26" stroke-width="1.5"/>
  <g transform="translate(558 290)">
    <ellipse rx="146" ry="34" fill="url(#orb)" opacity=".55"/>
    <ellipse rx="112" ry="24" fill="none" stroke="#f59e0b" stroke-opacity=".75" stroke-width="3"/>
    <ellipse rx="72" ry="15" fill="none" stroke="#fdba74" stroke-opacity=".85" stroke-width="2"/>
  </g>
  <!-- Central holographic arena reticle emblem -->
  <g transform="translate(558 178)">
    <circle r="68" fill="#1c0d09" fill-opacity=".75" stroke="#fb923c" stroke-width="2.5"/>
    <circle r="48" fill="none" stroke="#f59e0b" stroke-opacity=".6" stroke-width="1.8" stroke-dasharray="10 6"/>
    <path stroke="#fde68a" stroke-width="4" stroke-linecap="round" d="M0 -82V-52M0 52V82M-82 0H-52M52 0H82"/>
    <path fill="#f97316" d="M0 -28 L24 0 L0 28 L-24 0 Z"/>
    <circle r="9" fill="#fef3c7"/>
  </g>`

	case "gameplay":
		// Tactical Armory & Pedestal Showcase (inspired by OpenPak Rewards badge spotlight).
		skyTop, skyMid, skyBot = "#0a202c", "#0f2e3b", "#08141e"
		accentA, accentB, pillText = "#53d3c4", "#f97316", "#ccfbf1"
		sceneSVG = `
  <!-- Dramatic overhead spotlight cone -->
  <polygon points="484,0 644,0 742,360 386,360" fill="url(#beam)" opacity=".32"/>
  <!-- Glowing telemetry arcs -->
  <g transform="translate(564 176)" fill="none">
    <circle r="126" stroke="#53d3c4" stroke-opacity=".24" stroke-width="1.5"/>
    <circle r="96" stroke="#53d3c4" stroke-opacity=".42" stroke-width="2" stroke-dasharray="14 8"/>
    <circle r="66" stroke="#fb923c" stroke-opacity=".48" stroke-width="2"/>
  </g>
  <!-- Illuminated Rewards-style circular pedestal -->
  <g transform="translate(564 300)">
    <ellipse cx="0" cy="18" rx="134" ry="26" fill="#07131c" stroke="#53d3c4" stroke-opacity=".4" stroke-width="2"/>
    <ellipse cx="0" cy="6" rx="108" ry="18" fill="#113640" stroke="#92ebdc" stroke-opacity=".75" stroke-width="2"/>
    <ellipse cx="0" cy="4" rx="74" ry="10" fill="#53d3c4" fill-opacity=".3"/>
  </g>
  <!-- Stylized armored power core / gear emblem floating above pedestal -->
  <g transform="translate(500 104)">
    <path fill="url(#orb)" stroke="#ccfbf1" stroke-opacity=".7" stroke-width="2.5" d="M64 8 L112 34 L106 96 L64 128 L22 96 L16 34 Z"/>
    <path fill="#0b1c29" fill-opacity=".78" d="M64 26 L94 43 L90 86 L64 106 L38 86 L34 43 Z"/>
    <polygon points="64,38 78,66 64,94 50,66" fill="#fb923c"/>
    <polygon points="64,48 72,66 64,84 56,66" fill="#fef3c7"/>
  </g>
  <!-- Floating dust motes in spotlight -->
  <g fill="#92ebdc" opacity=".8">
    <circle cx="470" cy="136" r="2.2"/><circle cx="652" cy="122" r="2.5"/><circle cx="614" cy="242" r="2"/>
    <circle cx="512" cy="246" r="1.8"/><circle cx="564" cy="68" r="2.4"/>
  </g>`

	case "visual":
		// Aurora Retro-Synth Horizon (inspired by OpenPak Rewards theme-moods banner).
		skyTop, skyMid, skyBot = "#121a3a", "#1e2759", "#0c1328"
		accentA, accentB, pillText = "#38bdf8", "#a78bfa", "#dbeafe"
		sceneSVG = `
  <!-- Starfield -->
  <g fill="#f8fafc">
    <circle cx="110" cy="44" r="1.5" opacity=".85"/><circle cx="218" cy="62" r="1.1" opacity=".6"/>
    <circle cx="332" cy="36" r="1.4" opacity=".75"/><circle cx="468" cy="52" r="1.7" opacity=".9"/>
    <circle cx="610" cy="38" r="1.3" opacity=".7"/><circle cx="722" cy="66" r="1.6" opacity=".85"/>
  </g>
  <!-- Luminous aurora ribbons -->
  <path d="M0 156 C140 84, 260 202, 420 112 C560 36, 680 132, 800 76 L800 176 C660 226, 540 128, 400 198 C250 270, 120 176, 0 222 Z" fill="url(#beam)" opacity=".38"/>
  <path d="M80 124 C220 58, 360 162, 520 82 C640 24, 730 96, 800 62 L800 126 C700 162, 600 94, 480 150 C340 212, 210 122, 80 170 Z" fill="url(#beam2)" opacity=".34"/>
  <!-- Glowing horizon sun/orb -->
  <circle cx="590" cy="238" r="68" fill="url(#orb)" opacity=".9"/>
  <!-- Obsidian jagged mountain ridge -->
  <path d="M0 278 L98 202 L182 246 L278 176 L372 240 L466 192 L548 242 L658 170 L748 226 L800 196 L800 286 L0 286 Z" fill="#0d152e"/>
  <!-- Reflective synth-lake & glowing perspective grid -->
  <rect x="0" y="286" width="800" height="164" fill="#091024"/>
  <g stroke="#38bdf8" stroke-opacity=".28" stroke-width="1.2">
    <path d="M0 304 H800 M0 326 H800 M0 356 H800 M0 396 H800"/>
    <path d="M400 286 L120 450 M400 286 L270 450 M400 286 V450 M400 286 L530 450 M400 286 L680 450"/>
  </g>
  <!-- Water reflection shimmer -->
  <ellipse cx="590" cy="316" rx="92" ry="12" fill="#38bdf8" fill-opacity=".28"/>
  <ellipse cx="590" cy="342" rx="56" ry="7" fill="#a78bfa" fill-opacity=".26"/>`

	default:
		// Single Player: Starbase Hangar & Armored Marine Pedestal (inspired by OpenPak Rewards astroneer-suit hangar!).
		skyTop, skyMid, skyBot = "#1a1324", "#2e1620", "#101622"
		accentA, accentB, pillText = "#ef4444", "#f97316", "#ffe4e6"
		sceneSVG = `
  <!-- Distant crimson nebula & ringed planet seen through hangar viewport -->
  <g transform="translate(552 152)">
    <circle r="118" fill="url(#orb)" opacity=".88"/>
    <ellipse rx="172" ry="28" transform="rotate(-11)" fill="none" stroke="#fda4af" stroke-opacity=".46" stroke-width="4"/>
    <ellipse rx="148" ry="21" transform="rotate(-11)" fill="none" stroke="#fdba74" stroke-opacity=".4" stroke-width="1.8"/>
    <circle cx="-122" cy="-54" r="11" fill="#fca5a5" fill-opacity=".6"/>
  </g>
  <!-- Symmetrical sci-fi bulkhead hangar doorway frame -->
  <path d="M0 0 H800 V450 H718 V126 L652 64 H148 L82 126 V450 H0 Z" fill="#131e2c" stroke="#f97316" stroke-opacity=".26" stroke-width="1.5"/>
  <path d="M82 126 L148 64 H652 L718 126" fill="none" stroke="#fb923c" stroke-opacity=".42" stroke-width="2.5"/>
  <!-- Overhead bulkhead light strips -->
  <rect x="196" y="24" width="128" height="8" rx="4" fill="#fb923c" fill-opacity=".75"/>
  <rect x="476" y="24" width="128" height="8" rx="4" fill="#fb923c" fill-opacity=".75"/>
  <!-- Hangar floor deck & glowing guide lanes -->
  <path d="M82 308 H718 L800 450 H0 Z" fill="#0d1724" stroke="#ef4444" stroke-opacity=".28" stroke-width="1.5"/>
  <path d="M250 308 L156 450 M550 308 L644 450" stroke="#f97316" stroke-opacity=".35" stroke-width="2"/>
  <!-- Dramatic spotlight on armored marine centerpiece -->
  <polygon points="484,64 624,64 694,330 414,330" fill="url(#beam)" opacity=".24"/>
  <!-- Illuminated circular platform -->
  <g transform="translate(554 312)">
    <ellipse rx="108" ry="18" fill="#1b2a3b" stroke="#f97316" stroke-opacity=".75" stroke-width="2.5"/>
    <ellipse rx="72" ry="11" fill="#ef4444" fill-opacity=".34"/>
  </g>
  <!-- Rim-lit armored marine helmet bust -->
  <g transform="translate(476 112)">
    <path fill="#1c2a3a" stroke="#fca5a5" stroke-opacity=".65" stroke-width="2.2" d="M78 14 L126 36 L136 86 L116 134 L78 148 L40 134 L20 86 L30 36 Z"/>
    <path fill="#ef4444" fill-opacity=".32" d="M36 44 L78 30 L120 44 L114 58 L78 48 L42 58 Z"/>
    <path fill="#0b1521" d="M36 66 L78 54 L120 66 L112 94 L78 102 L44 94 Z"/>
    <path fill="#f97316" d="M44 72 L73 66 V90 L50 87 Z"/>
    <path fill="#fbbf24" d="M112 72 L83 66 V90 L106 87 Z"/>
    <path stroke="#0b1521" stroke-width="7" stroke-linecap="round" d="M56 120 L78 126 L100 120"/>
    <path stroke="#f97316" stroke-opacity=".6" stroke-width="2.5" stroke-linecap="round" d="M62 110 H94"/>
  </g>`
	}

	// Deterministic subtle sparkle positions so community mods feel individual.
	sx1 := 90 + (seed*37)%260
	sy1 := 86 + (seed*29)%90
	sx2 := 210 + (seed*53)%220
	sy2 := 62 + (seed*41)%80

	lines := wrapLines(title, 22, 2)
	titleSVG := ""
	if len(lines) == 1 {
		titleSVG = fmt.Sprintf(`<text x="44" y="366" fill="#ffffff" font-family="ui-rounded,system-ui,-apple-system,sans-serif" font-size="40" font-weight="800" letter-spacing="-0.03em">%s</text>`,
			template.HTMLEscapeString(lines[0]))
	} else {
		titleSVG = fmt.Sprintf(`<text x="44" y="324" fill="#ffffff" font-family="ui-rounded,system-ui,-apple-system,sans-serif" font-size="36" font-weight="800" letter-spacing="-0.03em">%s</text>
  <text x="44" y="368" fill="#ffffff" font-family="ui-rounded,system-ui,-apple-system,sans-serif" font-size="36" font-weight="800" letter-spacing="-0.03em">%s</text>`,
			template.HTMLEscapeString(lines[0]), template.HTMLEscapeString(lines[1]))
	}

	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 800 450" fill="none">
  <defs>
    <linearGradient id="sky" x1="0" y1="0" x2="0" y2="450" gradientUnits="userSpaceOnUse">
      <stop offset="0%%" stop-color="%s"/>
      <stop offset="56%%" stop-color="%s"/>
      <stop offset="100%%" stop-color="%s"/>
    </linearGradient>
    <radialGradient id="orb" cx="42%%" cy="38%%" r="58%%">
      <stop offset="0%%" stop-color="%s" stop-opacity="0.92"/>
      <stop offset="58%%" stop-color="%s" stop-opacity="0.48"/>
      <stop offset="100%%" stop-color="%s" stop-opacity="0"/>
    </radialGradient>
    <linearGradient id="beam" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%%" stop-color="%s" stop-opacity="0.85"/>
      <stop offset="100%%" stop-color="%s" stop-opacity="0"/>
    </linearGradient>
    <linearGradient id="beam2" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%%" stop-color="%s" stop-opacity="0.85"/>
      <stop offset="100%%" stop-color="%s" stop-opacity="0"/>
    </linearGradient>
    <linearGradient id="scrim" x1="0" y1="190" x2="0" y2="450" gradientUnits="userSpaceOnUse">
      <stop offset="0%%" stop-color="#07111a" stop-opacity="0"/>
      <stop offset="48%%" stop-color="#07111a" stop-opacity="0.58"/>
      <stop offset="100%%" stop-color="#07111a" stop-opacity="0.94"/>
    </linearGradient>
    <linearGradient id="rule" x1="44" y1="0" x2="210" y2="0" gradientUnits="userSpaceOnUse">
      <stop offset="0%%" stop-color="%s"/>
      <stop offset="100%%" stop-color="%s"/>
    </linearGradient>
  </defs>
  <rect width="800" height="450" fill="url(#sky)"/>
  %s
  <!-- Individual subtle star accents -->
  <g fill="%s" opacity=".78">
    <path d="M%d %d l3 7 7 3 -7 3 -3 7 -3 -7 -7 -3 7 -3 Z"/>
    <circle cx="%d" cy="%d" r="2.6"/>
  </g>
  <!-- Editorial bottom vignette scrim for crisp legibility -->
  <rect width="800" height="450" fill="url(#scrim)"/>
  <rect x="44" y="280" width="84" height="4" rx="2" fill="url(#rule)"/>
  <!-- Mod title & subtitle -->
  %s
  <text x="44" y="404" fill="#cbd5e1" font-family="system-ui,-apple-system,sans-serif" font-size="18" font-weight="600">%s</text>
  <text x="756" y="404" text-anchor="end" fill="%s" fill-opacity="0.85" font-family="ui-rounded,system-ui,-apple-system,sans-serif" font-size="12" font-weight="800" letter-spacing="0.14em">OPENDOOM · %s</text>
</svg>`,
		skyTop, skyMid, skyBot,
		accentA, accentB, accentB,
		accentA, accentA,
		accentB, accentB,
		accentA, accentB,
		sceneSVG,
		pillText, sx1, sy1, sx2, sy2,
		titleSVG,
		template.HTMLEscapeString(truncate(meta, 46)),
		pillText, template.HTMLEscapeString(strings.ToUpper(cat)),
	)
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
