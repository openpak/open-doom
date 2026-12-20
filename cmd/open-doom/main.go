// Command open-doom runs OpenDoom (doom.openpak.org), OpenPak's community WAD
// mod portal and in-game Mods backend for DOOM + DOOM II.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/openpak/open-doom/internal/auth"
	"github.com/openpak/open-doom/internal/bnet"
	"github.com/openpak/open-doom/internal/erase"
	"github.com/openpak/open-doom/internal/identity"
	"github.com/openpak/open-doom/internal/seed"
	"github.com/openpak/open-doom/internal/store"
	"github.com/openpak/open-doom/internal/web"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	dsn := os.Getenv("OPENDOOM_DATABASE_URL")
	if dsn == "" {
		return errors.New("OPENDOOM_DATABASE_URL is required")
	}
	dataDir := env("OPENDOOM_DATA_DIR", "/data")
	if err := os.MkdirAll(filepath.Join(dataDir, "wads"), 0o755); err != nil {
		return fmt.Errorf("create wads dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "media"), 0o755); err != nil {
		return fmt.Errorf("create media dir: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := openStore(ctx, dsn, log)
	if err != nil {
		return err
	}
	defer st.Close()

	seedDir := env("OPENDOOM_SEED_DIR", filepath.Join(dataDir, "seed"))
	if err := seed.ImportDir(ctx, st, dataDir, seedDir, log); err != nil {
		log.Warn("seed import failed", "err", err)
	}

	nxKey := os.Getenv("NX_INTERNAL_KEY")
	if nxKey == "" {
		nxKey = os.Getenv("OPENPAK_INTERNAL_KEY")
	}
	idClient := identity.New(os.Getenv("NX_BAAS_API_URL"), nxKey)

	var moderators []string
	for _, id := range strings.Split(os.Getenv("WEBSITE_ADMIN_ACCOUNT_IDS"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			moderators = append(moderators, id)
		}
	}

	webSrv, err := web.New(web.Config{
		Store:   st,
		DataDir: dataDir,
		Auth: auth.New(auth.Config{
			PublicURL:   os.Getenv("OPENDOOM_PUBLIC_URL"),
			OpenPakURL:  os.Getenv("OPENDOOM_WEBSITE_URL"),
			InternalURL: os.Getenv("OPENDOOM_SSO_URL"),
			Secret:      os.Getenv("SSO_CLIENT_OPENDOOM_SECRET"),
			SessionKey:  os.Getenv("OPENDOOM_SESSION_KEY"),
			Log:         log,
		}),
		CSRFSecret:   os.Getenv("OPENDOOM_CSRF_SECRET"),
		PublicURL:    os.Getenv("OPENDOOM_PUBLIC_URL"),
		WebsiteURL:   os.Getenv("OPENDOOM_WEBSITE_URL"),
		OpenVerseURL: os.Getenv("OPENDOOM_OPENVERSE_URL"),
		ModeratorIDs: moderators,
		Log:          log,
	})
	if err != nil {
		return err
	}

	bnetSvc := bnet.New(bnet.Config{
		Store:         st,
		Identity:      idClient,
		DataDir:       dataDir,
		FallbackCover: web.CategoryFallbackJPEG,
		Log:           log,
	})

	webHandler := webSrv.Handler()
	bnetHandler := bnetSvc.Handler()
	rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if xf := r.Header.Get("X-Forwarded-Host"); xf != "" {
			host = xf
		}
		if r.URL.Path == "/healthz" {
			webHandler.ServeHTTP(w, r)
			return
		}
		if bnet.IsBnetHost(host) || bnet.IsBnetPath(r.URL.Path) {
			bnetHandler.ServeHTTP(w, r)
			return
		}
		webHandler.ServeHTTP(w, r)
	})

	hs := &http.Server{
		Addr:              env("OPENDOOM_HTTP_ADDR", ":20164"),
		Handler:           rootHandler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      180 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	es := &http.Server{
		Addr:              env("ERASE_ADDR", ":9099"),
		Handler:           (&erase.Service{Store: st, Key: os.Getenv("ACCOUNT_ERASE_KEY"), Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
		_ = es.Shutdown(sctx)
	}()
	go func() {
		if err := es.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("erase listener", "err", err)
		}
	}()

	log.Info("listening", "addr", hs.Addr, "erase", es.Addr, "identity", idClient != nil)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http: %w", err)
	}
	return nil
}

func openStore(ctx context.Context, dsn string, log *slog.Logger) (*store.Store, error) {
	var err error
	for i := 0; i < 30; i++ {
		var st *store.Store
		if st, err = store.Open(ctx, dsn); err == nil {
			return st, nil
		}
		log.Warn("database not ready", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, err
}
