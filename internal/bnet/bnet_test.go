package bnet

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openpak/open-doom/internal/identity"
	"github.com/openpak/open-doom/internal/store"
	"github.com/openpak/open-doom/internal/wad"
)

type fakeStore struct {
	mods     map[int64]store.Mod
	prefs    map[string]map[int64]store.UserPref
	sessions map[string]store.BnetSession
	reports  int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		mods:     map[int64]store.Mod{},
		prefs:    map[string]map[int64]store.UserPref{},
		sessions: map[string]store.BnetSession{},
	}
}

func (f *fakeStore) applyPref(m store.Mod, acc string) store.Mod {
	if p, ok := f.prefs[acc][m.ID]; ok {
		m.ViewerSubscribed = p.Subscribed
		m.ViewerBookmarked = p.Bookmarked
		m.ViewerLiked = p.Liked
	}
	return m
}

func (f *fakeStore) ListMods(_ context.Context, flt store.ModFilter) ([]store.Mod, int, error) {
	var out []store.Mod
	for _, m := range f.mods {
		if m.Hidden {
			continue
		}
		if flt.FeaturedOnly && !m.Featured {
			continue
		}
		out = append(out, f.applyPref(m, flt.ViewerAccountID))
	}
	return out, len(out), nil
}

func (f *fakeStore) GetMod(_ context.Context, id int64, viewer string) (store.Mod, error) {
	m, ok := f.mods[id]
	if !ok {
		return store.Mod{}, store.ErrNotFound
	}
	return f.applyPref(m, viewer), nil
}

func (f *fakeStore) GetModsByIDs(_ context.Context, ids []int64, viewer string) ([]store.Mod, error) {
	var out []store.Mod
	for _, id := range ids {
		if m, ok := f.mods[id]; ok && !m.Hidden {
			out = append(out, f.applyPref(m, viewer))
		}
	}
	return out, nil
}

func (f *fakeStore) ListSubscribedMods(_ context.Context, acc string, _, _ int) ([]store.Mod, int, error) {
	var out []store.Mod
	for id, p := range f.prefs[acc] {
		if p.Subscribed {
			if m, ok := f.mods[id]; ok {
				out = append(out, f.applyPref(m, acc))
			}
		}
	}
	return out, len(out), nil
}

func (f *fakeStore) SetPref(_ context.Context, acc string, modID int64, sub, book, liked *bool) (store.UserPref, error) {
	if _, ok := f.mods[modID]; !ok {
		return store.UserPref{}, store.ErrNotFound
	}
	if f.prefs[acc] == nil {
		f.prefs[acc] = map[int64]store.UserPref{}
	}
	p := f.prefs[acc][modID]
	p.AccountID = acc
	p.ModID = modID
	if sub != nil {
		p.Subscribed = *sub
	}
	if book != nil {
		p.Bookmarked = *book
	}
	if liked != nil {
		p.Liked = *liked
	}
	f.prefs[acc][modID] = p
	return p, nil
}

func (f *fakeStore) IncrementDownload(_ context.Context, modID int64) error {
	m := f.mods[modID]
	m.Downloads++
	f.mods[modID] = m
	return nil
}

func (f *fakeStore) CreateReport(_ context.Context, _ int64, _, _, _ string) error {
	f.reports++
	return nil
}

func (f *fakeStore) SaveBnetSession(_ context.Context, sess store.BnetSession) error {
	f.sessions[sess.SessionID] = sess
	return nil
}

func (f *fakeStore) GetBnetSession(_ context.Context, id string) (store.BnetSession, error) {
	if s, ok := f.sessions[id]; ok {
		return s, nil
	}
	return store.BnetSession{}, store.ErrNotFound
}

func (f *fakeStore) GetBnetSessionByToken(_ context.Context, tok string) (store.BnetSession, error) {
	for _, s := range f.sessions {
		if s.LoginToken == tok {
			return s, nil
		}
	}
	return store.BnetSession{}, store.ErrNotFound
}

type fakeID struct{}

func (fakeID) VerifyNSA(_ context.Context, _ string) (identity.Identity, error) {
	return identity.Identity{
		PID:       123456,
		AccountID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		Nickname:  "Doomguy",
	}, nil
}

func TestBnetFullLifecycle(t *testing.T) {
	dir := t.TempDir()
	wadDir := filepath.Join(dir, "wads")
	if err := os.MkdirAll(wadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := wad.BuildMinimalPWAD(map[string][]byte{"MAP01": []byte("mapdata")})
	if err := os.WriteFile(filepath.Join(wadDir, "1.wad"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := wad.Inspect(raw)
	if err != nil {
		t.Fatal(err)
	}

	fs := newFakeStore()
	fs.mods[1] = store.Mod{
		ID:          1,
		Slug:        "freedoom-test",
		Name:        "Freedoom Test",
		Summary:     "Open-license test WAD",
		AuthorName:  "Freedoom Project",
		Category:    "megawad",
		Featured:    true,
		WadFilename: "freedoom.wad",
		WadPath:     "wads/1.wad",
		WadType:     info.Type,
		WadSize:     info.Size,
		WadSHA1:     info.SHA1,
		WadMD5:      info.MD5,
		Version:     "1.0",
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}

	svc := New(Config{Store: fs, Identity: fakeID{}, DataDir: dir})
	h := svc.Handler()

	// 1. External login with Switch NSA JWT
	loginBody := bytes.NewBufferString(`{"token":"eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2lnbmF0dXJlMTIzNDU2Nzg5MA","platform":"NINTENDONSA"}`)
	req := httptest.NewRequest(http.MethodPost, "https://api.bethesda.net/session/external-login", loginBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("external-login status = %d", rec.Code)
	}
	var loginResp struct {
		Platform struct {
			Code     int `json:"code"`
			Response struct {
				SessionToken string `json:"session_token"`
				Username     string `json:"username"`
			} `json:"response"`
		} `json:"platform"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginResp); err != nil {
		t.Fatal(err)
	}
	if loginResp.Platform.Code != 2000 || loginResp.Platform.Response.SessionToken == "" || loginResp.Platform.Response.Username != "Doomguy" {
		t.Fatalf("unexpected login response: %+v", loginResp)
	}
	sid := loginResp.Platform.Response.SessionToken

	// 2. Curated list
	req = httptest.NewRequest(http.MethodGet, "https://ugcmods.bethesda.net/ugcmods/v2/curated", nil)
	req.Header.Set("X-Access-Token", sid)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("curated status = %d", rec.Code)
	}

	// 3. Subscribe to mod 1
	req = httptest.NewRequest(http.MethodPost, "https://ugcmods.bethesda.net/ugcmods/v2/content/1/preference", bytes.NewBufferString(`{"subscribed":true}`))
	req.Header.Set("X-Access-Token", sid)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("preference status = %d", rec.Code)
	}

	// 4. List subscribed mods
	req = httptest.NewRequest(http.MethodGet, "https://ugcmods.bethesda.net/ugcmods/v2/content/subscribe", nil)
	req.Header.Set("X-Access-Token", sid)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("Freedoom Test")) {
		t.Fatalf("subscribe list failed: %d %s", rec.Code, rec.Body.String())
	}

	// 5. Range download of WAD
	req = httptest.NewRequest(http.MethodGet, "https://ugcmods.bethesda.net/bnet-files/1/freedoom.wad", nil)
	req.Header.Set("Range", "bytes=0-15")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 16 {
		t.Fatalf("range download status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if fs.mods[1].Downloads != 1 {
		t.Fatalf("expected 1 download recorded, got %d", fs.mods[1].Downloads)
	}
}
