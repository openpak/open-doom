package web

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openpak/open-doom/internal/auth"
	"github.com/openpak/open-doom/internal/store"
)

type stubStore struct {
	mods map[int64]store.Mod
}

func (s *stubStore) Ping(context.Context) error { return nil }
func (s *stubStore) Stats(context.Context) (store.SiteStats, error) {
	return store.SiteStats{Mods: int64(len(s.mods)), Downloads: 42, Subscribers: 7, Creators: 1}, nil
}
func (s *stubStore) ListMods(_ context.Context, _ store.ModFilter) ([]store.Mod, int, error) {
	var out []store.Mod
	for _, m := range s.mods {
		out = append(out, m)
	}
	return out, len(out), nil
}
func (s *stubStore) GetMod(_ context.Context, id int64, _ string) (store.Mod, error) {
	m, ok := s.mods[id]
	if !ok {
		return store.Mod{}, store.ErrNotFound
	}
	return m, nil
}
func (s *stubStore) ListSubscribedMods(context.Context, string, int, int) ([]store.Mod, int, error) {
	return nil, 0, nil
}
func (s *stubStore) CreateMod(_ context.Context, m store.Mod) (store.Mod, error) {
	m.ID = int64(len(s.mods) + 1)
	s.mods[m.ID] = m
	return m, nil
}
func (s *stubStore) SetPref(context.Context, string, int64, *bool, *bool, *bool) (store.UserPref, error) {
	return store.UserPref{}, nil
}
func (s *stubStore) IncrementDownload(context.Context, int64) error          { return nil }
func (s *stubStore) CreateReport(context.Context, int64, string, string, string) error {
	return nil
}
func (s *stubStore) ListReports(context.Context, string) ([]store.Report, error) { return nil, nil }
func (s *stubStore) ResolveReport(context.Context, int64, string) error          { return nil }
func (s *stubStore) SetModHidden(context.Context, int64, bool) error             { return nil }
func (s *stubStore) DeleteMod(context.Context, int64, string, bool) (store.Mod, error) {
	return store.Mod{}, nil
}

func TestWebPagesAndHealth(t *testing.T) {
	st := &stubStore{
		mods: map[int64]store.Mod{
			1: {
				ID:          1,
				Slug:        "freedoom-phase-1",
				Name:        "Freedoom: Phase 1",
				Summary:     "Open-license DOOM campaign",
				AuthorName:  "Freedoom Project",
				Category:    "megawad",
				Featured:    true,
				WadFilename: "freedoom1.wad",
				WadType:     "IWAD",
				WadSize:     1048576,
				Maps:        []string{"E1M1", "E1M2"},
				Version:     "0.13.0",
				License:     "BSD-3-Clause",
				CreatedAt:   time.Now().UTC(),
			},
		},
	}

	srv, err := New(Config{
		Store:   st,
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/healthz", `"ok":true`},
		{"/", "Freedoom: Phase 1"},
		{"/mods", "Browse Mods"},
		{"/mods/1", "E1M1"},
		{"/media/1", "WEBP"},
		{"/static/opendoom.svg", "<svg"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", tc.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("GET %s missing %q", tc.path, tc.want)
		}
	}
}

func TestWebAdditionalPagesAndAssets(t *testing.T) {
	st := &stubStore{
		mods: map[int64]store.Mod{
			1: {
				ID:          1,
				Slug:        "freedoom-phase-1",
				Name:        "Freedoom: Phase 1",
				Summary:     "Open-license DOOM campaign",
				AuthorName:  "Freedoom Project",
				Category:    "megawad",
				Featured:    true,
				WadFilename: "freedoom1.wad",
				WadType:     "IWAD",
				WadSize:     1048576,
				Maps:        []string{"E1M1", "E1M2"},
				Version:     "0.13.0",
				License:     "BSD-3-Clause",
				CreatedAt:   time.Now().UTC(),
			},
		},
	}

	srv, err := New(Config{
		Store:   st,
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	for _, tc := range []struct {
		path   string
		status int
		want   string
	}{
		{"/creators/Freedoom%20Project", http.StatusOK, "Freedoom Project"},
		{"/mods/999", http.StatusNotFound, "Back to OpenDoom"},
		{"/static/site.css", http.StatusOK, "M PLUS Rounded 1c"},
		{"/static/hero-doom.svg", http.StatusOK, "<svg"},
		{"/static/pillselect.js", http.StatusOK, "data-pillselect"},
		{"/static/fonts/mplus-rounded-700.woff2", http.StatusOK, ""},
		{"/static/categories/singleplayer.webp", http.StatusOK, "WEBP"},
		{"/media/1", http.StatusOK, "WEBP"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("GET %s = %d, want %d", tc.path, rec.Code, tc.status)
		}
		if tc.want != "" && !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("GET %s missing %q", tc.path, tc.want)
		}
	}

	// Verify authenticated templates render cleanly without runtime template errors.
	u := &auth.User{ID: "acct-1", DisplayName: "Doomguy"}
	bd := baseData{
		Title:        "Test",
		Nav:          "library",
		Path:         "/library",
		Asset:        "2",
		User:         u,
		IsModerator:  true,
		SSOEnabled:   true,
		WebsiteURL:   "https://openpak.org",
		OpenVerseURL: "https://verse.openpak.org",
		CSRF:         "tok123",
	}
	for _, tc := range []struct {
		name string
		data any
		want string
	}{
		{"upload", struct {
			baseData
			Categories []string
		}{bd, store.ValidCategories}, `name="wad"`},
		{"library", struct {
			baseData
			Subscribed []store.Mod
			Authored   []store.Mod
		}{bd, []store.Mod{st.mods[1]}, nil}, "Subscribed Mods"},
		{"reports", struct {
			baseData
			Reports []store.Report
		}{bd, []store.Report{{ID: 1, ModID: 1, ModName: "Freedoom: Phase 1", Reason: "Other", Details: "Test", CreatedAt: time.Now().UTC()}}}, "Moderation Reports"},
	} {
		rec := httptest.NewRecorder()
		srv.render(rec, tc.name, http.StatusOK, tc.data)
		if rec.Code != http.StatusOK {
			t.Fatalf("render %s = %d", tc.name, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("render %s missing %q", tc.name, tc.want)
		}
	}

	// Verify fallback SVG covers for every category are well-formed XML without format errors.
	for i, cat := range store.ValidCategories {
		svg := renderFallbackCover(store.Mod{
			ID:         int64(i + 1),
			Name:       "Test WAD & Arena: " + cat,
			AuthorName: "Marine",
			Category:   cat,
			WadSize:    2 << 20,
			Maps:       []string{"MAP01", "MAP02"},
		}, true)
		if strings.Contains(svg, "%!") {
			t.Fatalf("fallback SVG for %s has fmt error: %s", cat, svg)
		}
		var doc any
		if err := xml.Unmarshal([]byte(svg), &doc); err != nil {
			t.Fatalf("fallback SVG for %s is invalid XML: %v", cat, err)
		}
	}
}
