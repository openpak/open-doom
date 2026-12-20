// Package seed imports pre-packaged open-license WAD mods from a seed directory
// on startup so OpenDoom always launches with playable community content.
package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/openpak/open-doom/internal/store"
	"github.com/openpak/open-doom/internal/wad"
)

// Manifest describes a single open-license WAD mod inside a seed directory.
type Manifest struct {
	Slug            string   `json:"slug"`
	Name            string   `json:"name"`
	Summary         string   `json:"summary"`
	Description     string   `json:"description"`
	AuthorName      string   `json:"author_name"`
	AuthorOfficial  bool     `json:"author_official"`
	Category        string   `json:"category"`
	Tags            []string `json:"tags"`
	Featured        bool     `json:"featured"`
	FeaturedSection string   `json:"featured_section"`
	WadFile         string   `json:"wad_file"`
	CoverFile       string   `json:"cover_file"`
	License         string   `json:"license"`
	Version         string   `json:"version"`
	ReleaseNotes    string   `json:"release_notes"`
}

// ImportDir scans seedDir for *.json manifests, validates each referenced WAD,
// copies assets into dataDir/wads and dataDir/media, and upserts the mod record.
func ImportDir(ctx context.Context, st *store.Store, dataDir, seedDir string, log *slog.Logger) error {
	if seedDir == "" {
		return nil
	}
	entries, err := os.ReadDir(seedDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "wads"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "media"), 0o755); err != nil {
		return err
	}

	imported := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		rawMeta, err := os.ReadFile(filepath.Join(seedDir, entry.Name()))
		if err != nil {
			log.Warn("seed: read manifest", "file", entry.Name(), "err", err)
			continue
		}
		var mf Manifest
		if err := json.Unmarshal(rawMeta, &mf); err != nil {
			log.Warn("seed: parse manifest", "file", entry.Name(), "err", err)
			continue
		}
		if mf.Slug == "" || mf.Name == "" || mf.WadFile == "" {
			continue
		}
		srcWad := filepath.Join(seedDir, filepath.Base(mf.WadFile))
		rawWad, err := os.ReadFile(srcWad)
		if err != nil {
			log.Warn("seed: read wad", "slug", mf.Slug, "err", err)
			continue
		}
		info, err := wad.Inspect(rawWad)
		if err != nil {
			log.Warn("seed: invalid wad", "slug", mf.Slug, "err", err)
			continue
		}

		wadRel := filepath.ToSlash(filepath.Join("wads", mf.Slug+".wad"))
		dstWad := filepath.Join(dataDir, wadRel)
		if err := copyIfNeeded(srcWad, dstWad); err != nil {
			log.Warn("seed: copy wad", "slug", mf.Slug, "err", err)
			continue
		}

		coverRel := ""
		if mf.CoverFile != "" {
			srcCover := filepath.Join(seedDir, filepath.Base(mf.CoverFile))
			if _, err := os.Stat(srcCover); err == nil {
				ext := strings.ToLower(filepath.Ext(srcCover))
				if ext == "" {
					ext = ".jpg"
				}
				coverRel = filepath.ToSlash(filepath.Join("media", mf.Slug+ext))
				if err := copyIfNeeded(srcCover, filepath.Join(dataDir, coverRel)); err != nil {
					log.Warn("seed: copy cover", "slug", mf.Slug, "err", err)
					coverRel = ""
				}
			}
		}

		_, err = st.UpsertSeedMod(ctx, store.Mod{
			Slug:            mf.Slug,
			Name:            mf.Name,
			Summary:         mf.Summary,
			Description:     mf.Description,
			AuthorName:      mf.AuthorName,
			AuthorOfficial:  mf.AuthorOfficial,
			Category:        mf.Category,
			Tags:            mf.Tags,
			Featured:        mf.Featured,
			FeaturedSection: mf.FeaturedSection,
			WadFilename:     filepath.Base(mf.WadFile),
			WadPath:         wadRel,
			WadType:         info.Type,
			WadSize:         info.Size,
			WadSHA256:       info.SHA256,
			WadSHA1:         info.SHA1,
			WadMD5:          info.MD5,
			LumpCount:       info.LumpCount,
			Maps:            info.Maps,
			CoverPath:       coverRel,
			License:         mf.License,
			Version:         mf.Version,
			ReleaseNotes:    mf.ReleaseNotes,
		})
		if err != nil {
			return fmt.Errorf("seed upsert %s: %w", mf.Slug, err)
		}
		imported++
	}
	if imported > 0 {
		log.Info("seed mods synchronized", "count", imported)
	}
	return nil
}

func copyIfNeeded(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	if dstInfo, err := os.Stat(dst); err == nil && dstInfo.Size() == srcInfo.Size() {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
