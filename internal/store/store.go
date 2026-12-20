// Package store persists OpenDoom community WAD mods, player preferences
// (subscriptions, bookmarks, likes), moderation reports, and console sessions
// in PostgreSQL.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when a requested mod or session does not exist.
var ErrNotFound = errors.New("not found")

// ValidCategories lists the supported OpenDoom mod categories.
var ValidCategories = []string{
	"singleplayer",
	"coop",
	"deathmatch",
	"megawad",
	"gameplay",
	"visual",
}

// CategoryLabel returns a friendly player-facing label for a category slug.
func CategoryLabel(cat string) string {
	switch cat {
	case "singleplayer":
		return "Single Player"
	case "coop":
		return "Co-op"
	case "deathmatch":
		return "Deathmatch"
	case "megawad":
		return "Megawad"
	case "gameplay":
		return "Gameplay"
	case "visual":
		return "Visual & Audio"
	default:
		return "Community Mod"
	}
}

// NormalizeCategory maps user or API category input to a valid category slug.
func NormalizeCategory(cat string) string {
	c := strings.ToLower(strings.TrimSpace(cat))
	switch c {
	case "singleplayer", "single-player", "single player", "sp", "campaign":
		return "singleplayer"
	case "coop", "co-op", "cooperative":
		return "coop"
	case "deathmatch", "dm", "multiplayer", "pvp":
		return "deathmatch"
	case "megawad", "mega-wad", "episode", "total-conversion", "tc":
		return "megawad"
	case "gameplay", "weapons", "monsters":
		return "gameplay"
	case "visual", "audio", "graphics", "music":
		return "visual"
	default:
		return "singleplayer"
	}
}

// Mod represents a community WAD mod hosted on OpenDoom.
type Mod struct {
	ID              int64
	Slug            string
	Name            string
	Summary         string
	Description     string
	AuthorAccountID string
	AuthorName      string
	AuthorOfficial  bool
	Category        string
	Tags            []string
	Featured        bool
	FeaturedSection string
	WadFilename     string
	WadPath         string
	WadType         string
	WadSize         int64
	WadSHA256       string
	WadSHA1         string
	WadMD5          string
	LumpCount       int
	Maps            []string
	CoverPath       string
	License         string
	Version         string
	ReleaseNotes    string
	Downloads       int64
	Subscribers     int64
	Likes           int64
	Hidden          bool
	CreatedAt       time.Time
	UpdatedAt       time.Time

	// Per-viewer preference overlay (populated when ViewerAccountID is provided).
	ViewerSubscribed bool
	ViewerBookmarked bool
	ViewerLiked      bool
}

// UserPref represents a player's subscription/bookmark/like state for a mod.
type UserPref struct {
	AccountID  string
	ModID      int64
	Subscribed bool
	Bookmarked bool
	Liked      bool
}

// Report represents a player moderation report on a mod.
type Report struct {
	ID                int64
	ModID             int64
	ModName           string
	ModHidden         bool
	ReporterAccountID string
	Reason            string
	Details           string
	Status            string
	CreatedAt         time.Time
}

// BnetSession binds an in-game console session to an OpenPak account.
type BnetSession struct {
	SessionID   string
	LoginToken  string
	AccountID   string
	SwitchPID   int64
	DisplayName string
	BUID        string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// ModFilter controls catalog search, filtering, and sorting.
type ModFilter struct {
	Query           string
	Category        string
	AuthorAccountID string
	AuthorName      string
	FeaturedOnly    bool
	IncludeHidden   bool
	Sort            string // popular, newest, downloads, likes
	Limit           int
	Offset          int
	ViewerAccountID string
}

// SiteStats holds aggregate counts for the homepage.
type SiteStats struct {
	Mods        int64
	Downloads   int64
	Subscribers int64
	Creators    int64
}

// Store wraps the PostgreSQL connection pool.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects to PostgreSQL and ensures the OpenDoom schema exists.
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	cfg.MaxConns = 12
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect db: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}
	s := &Store{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}
	return s, nil
}

// Close closes the underlying pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *Store) migrate(ctx context.Context) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS mods (
	id                BIGSERIAL PRIMARY KEY,
	slug              TEXT UNIQUE NOT NULL,
	name              TEXT NOT NULL,
	summary           TEXT NOT NULL DEFAULT '',
	description       TEXT NOT NULL DEFAULT '',
	author_account_id TEXT NOT NULL DEFAULT '',
	author_name       TEXT NOT NULL,
	author_official   BOOLEAN NOT NULL DEFAULT FALSE,
	category          TEXT NOT NULL DEFAULT 'singleplayer',
	tags              TEXT[] NOT NULL DEFAULT '{}',
	featured          BOOLEAN NOT NULL DEFAULT FALSE,
	featured_section  TEXT NOT NULL DEFAULT '',
	wad_filename      TEXT NOT NULL,
	wad_path          TEXT NOT NULL,
	wad_type          TEXT NOT NULL DEFAULT 'PWAD',
	wad_size          BIGINT NOT NULL DEFAULT 0,
	wad_sha256        TEXT NOT NULL DEFAULT '',
	wad_sha1          TEXT NOT NULL DEFAULT '',
	wad_md5           TEXT NOT NULL DEFAULT '',
	lump_count        INT NOT NULL DEFAULT 0,
	maps              TEXT[] NOT NULL DEFAULT '{}',
	cover_path        TEXT NOT NULL DEFAULT '',
	license           TEXT NOT NULL DEFAULT 'Community',
	version           TEXT NOT NULL DEFAULT '1.0',
	release_notes     TEXT NOT NULL DEFAULT '',
	downloads         BIGINT NOT NULL DEFAULT 0,
	subscribers       BIGINT NOT NULL DEFAULT 0,
	likes             BIGINT NOT NULL DEFAULT 0,
	hidden            BOOLEAN NOT NULL DEFAULT FALSE,
	created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_mods_category ON mods (category) WHERE NOT hidden;
CREATE INDEX IF NOT EXISTS idx_mods_author ON mods (author_account_id) WHERE author_account_id <> '';
CREATE INDEX IF NOT EXISTS idx_mods_featured ON mods (featured, created_at DESC) WHERE NOT hidden;

CREATE TABLE IF NOT EXISTS user_prefs (
	account_id TEXT NOT NULL,
	mod_id     BIGINT NOT NULL REFERENCES mods(id) ON DELETE CASCADE,
	subscribed BOOLEAN NOT NULL DEFAULT FALSE,
	bookmarked BOOLEAN NOT NULL DEFAULT FALSE,
	liked      BOOLEAN NOT NULL DEFAULT FALSE,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (account_id, mod_id)
);
CREATE INDEX IF NOT EXISTS idx_user_prefs_sub ON user_prefs (account_id) WHERE subscribed;

CREATE TABLE IF NOT EXISTS reports (
	id                  BIGSERIAL PRIMARY KEY,
	mod_id              BIGINT NOT NULL REFERENCES mods(id) ON DELETE CASCADE,
	reporter_account_id TEXT NOT NULL DEFAULT '',
	reason              TEXT NOT NULL,
	details             TEXT NOT NULL DEFAULT '',
	status              TEXT NOT NULL DEFAULT 'open',
	created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_reports_status ON reports (status, created_at DESC);

CREATE TABLE IF NOT EXISTS bnet_sessions (
	session_id   TEXT PRIMARY KEY,
	login_token  TEXT NOT NULL DEFAULT '',
	account_id   TEXT NOT NULL,
	switch_pid   BIGINT NOT NULL DEFAULT 0,
	display_name TEXT NOT NULL,
	buid         TEXT NOT NULL,
	created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	expires_at   TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_bnet_sessions_token ON bnet_sessions (login_token) WHERE login_token <> '';
CREATE INDEX IF NOT EXISTS idx_bnet_sessions_account ON bnet_sessions (account_id);
`
	_, err := s.pool.Exec(ctx, ddl)
	return err
}

var nonSlugRE = regexp.MustCompile(`[^a-z0-9]+`)

// MakeSlug builds a URL-friendly slug from a mod name with an optional random suffix.
func MakeSlug(name string, unique bool) string {
	base := strings.Trim(nonSlugRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-")
	if base == "" {
		base = "doom-mod"
	}
	if len(base) > 48 {
		base = strings.TrimRight(base[:48], "-")
	}
	if !unique {
		return base
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return base + "-" + hex.EncodeToString(b[:])
}

const modSelectCols = `
	m.id, m.slug, m.name, m.summary, m.description,
	m.author_account_id, m.author_name, m.author_official,
	m.category, m.tags, m.featured, m.featured_section,
	m.wad_filename, m.wad_path, m.wad_type, m.wad_size,
	m.wad_sha256, m.wad_sha1, m.wad_md5, m.lump_count, m.maps,
	m.cover_path, m.license, m.version, m.release_notes,
	m.downloads, m.subscribers, m.likes, m.hidden,
	m.created_at, m.updated_at,
	COALESCE(p.subscribed, FALSE), COALESCE(p.bookmarked, FALSE), COALESCE(p.liked, FALSE)
`

func scanMod(row pgx.Row) (Mod, error) {
	var m Mod
	err := row.Scan(
		&m.ID, &m.Slug, &m.Name, &m.Summary, &m.Description,
		&m.AuthorAccountID, &m.AuthorName, &m.AuthorOfficial,
		&m.Category, &m.Tags, &m.Featured, &m.FeaturedSection,
		&m.WadFilename, &m.WadPath, &m.WadType, &m.WadSize,
		&m.WadSHA256, &m.WadSHA1, &m.WadMD5, &m.LumpCount, &m.Maps,
		&m.CoverPath, &m.License, &m.Version, &m.ReleaseNotes,
		&m.Downloads, &m.Subscribers, &m.Likes, &m.Hidden,
		&m.CreatedAt, &m.UpdatedAt,
		&m.ViewerSubscribed, &m.ViewerBookmarked, &m.ViewerLiked,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Mod{}, ErrNotFound
	}
	return m, err
}

// CreateMod inserts a new community mod.
func (s *Store) CreateMod(ctx context.Context, m Mod) (Mod, error) {
	if m.Slug == "" {
		m.Slug = MakeSlug(m.Name, true)
	}
	m.Category = NormalizeCategory(m.Category)
	if m.Tags == nil {
		m.Tags = []string{}
	}
	if m.Maps == nil {
		m.Maps = []string{}
	}
	if m.WadType == "" {
		m.WadType = "PWAD"
	}
	if m.Version == "" {
		m.Version = "1.0"
	}
	if m.License == "" {
		m.License = "Community"
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO mods (
			slug, name, summary, description,
			author_account_id, author_name, author_official,
			category, tags, featured, featured_section,
			wad_filename, wad_path, wad_type, wad_size,
			wad_sha256, wad_sha1, wad_md5, lump_count, maps,
			cover_path, license, version, release_notes
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24
		) RETURNING id, created_at, updated_at
	`,
		m.Slug, m.Name, m.Summary, m.Description,
		m.AuthorAccountID, m.AuthorName, m.AuthorOfficial,
		m.Category, m.Tags, m.Featured, m.FeaturedSection,
		m.WadFilename, m.WadPath, m.WadType, m.WadSize,
		m.WadSHA256, m.WadSHA1, m.WadMD5, m.LumpCount, m.Maps,
		m.CoverPath, m.License, m.Version, m.ReleaseNotes,
	).Scan(&m.ID, &m.CreatedAt, &m.UpdatedAt)
	return m, err
}

// UpsertSeedMod creates or updates an open-license seeded mod by slug without resetting stats.
func (s *Store) UpsertSeedMod(ctx context.Context, m Mod) (Mod, error) {
	m.Category = NormalizeCategory(m.Category)
	if m.Tags == nil {
		m.Tags = []string{}
	}
	if m.Maps == nil {
		m.Maps = []string{}
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO mods (
			slug, name, summary, description,
			author_account_id, author_name, author_official,
			category, tags, featured, featured_section,
			wad_filename, wad_path, wad_type, wad_size,
			wad_sha256, wad_sha1, wad_md5, lump_count, maps,
			cover_path, license, version, release_notes
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24
		)
		ON CONFLICT (slug) DO UPDATE SET
			name = EXCLUDED.name,
			summary = EXCLUDED.summary,
			description = EXCLUDED.description,
			author_name = EXCLUDED.author_name,
			author_official = EXCLUDED.author_official,
			category = EXCLUDED.category,
			tags = EXCLUDED.tags,
			featured = EXCLUDED.featured,
			featured_section = EXCLUDED.featured_section,
			wad_filename = EXCLUDED.wad_filename,
			wad_path = EXCLUDED.wad_path,
			wad_type = EXCLUDED.wad_type,
			wad_size = EXCLUDED.wad_size,
			wad_sha256 = EXCLUDED.wad_sha256,
			wad_sha1 = EXCLUDED.wad_sha1,
			wad_md5 = EXCLUDED.wad_md5,
			lump_count = EXCLUDED.lump_count,
			maps = EXCLUDED.maps,
			cover_path = CASE WHEN EXCLUDED.cover_path <> '' THEN EXCLUDED.cover_path ELSE mods.cover_path END,
			license = EXCLUDED.license,
			version = EXCLUDED.version,
			release_notes = EXCLUDED.release_notes,
			updated_at = NOW()
		RETURNING id, created_at, updated_at
	`,
		m.Slug, m.Name, m.Summary, m.Description,
		m.AuthorAccountID, m.AuthorName, m.AuthorOfficial,
		m.Category, m.Tags, m.Featured, m.FeaturedSection,
		m.WadFilename, m.WadPath, m.WadType, m.WadSize,
		m.WadSHA256, m.WadSHA1, m.WadMD5, m.LumpCount, m.Maps,
		m.CoverPath, m.License, m.Version, m.ReleaseNotes,
	).Scan(&m.ID, &m.CreatedAt, &m.UpdatedAt)
	return m, err
}

// GetMod fetches a mod by numeric ID.
func (s *Store) GetMod(ctx context.Context, id int64, viewerAccountID string) (Mod, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT `+modSelectCols+`
		FROM mods m
		LEFT JOIN user_prefs p ON p.mod_id = m.id AND p.account_id = $2
		WHERE m.id = $1
	`, id, viewerAccountID)
	return scanMod(row)
}

// GetModBySlug fetches a mod by its URL slug.
func (s *Store) GetModBySlug(ctx context.Context, slug, viewerAccountID string) (Mod, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT `+modSelectCols+`
		FROM mods m
		LEFT JOIN user_prefs p ON p.mod_id = m.id AND p.account_id = $2
		WHERE m.slug = $1
	`, slug, viewerAccountID)
	return scanMod(row)
}

// GetModsByIDs fetches multiple mods by numeric ID.
func (s *Store) GetModsByIDs(ctx context.Context, ids []int64, viewerAccountID string) ([]Mod, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+modSelectCols+`
		FROM mods m
		LEFT JOIN user_prefs p ON p.mod_id = m.id AND p.account_id = $2
		WHERE m.id = ANY($1) AND NOT m.hidden
		ORDER BY m.featured DESC, m.subscribers DESC, m.downloads DESC, m.id ASC
	`, ids, viewerAccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mod
	for rows.Next() {
		m, err := scanMod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListMods searches and filters mods with pagination.
func (s *Store) ListMods(ctx context.Context, f ModFilter) ([]Mod, int, error) {
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 24
	}
	if f.Offset < 0 {
		f.Offset = 0
	}

	where := []string{"1=1"}
	args := []any{f.ViewerAccountID}
	argN := 2

	if !f.IncludeHidden {
		where = append(where, "NOT m.hidden")
	}
	if f.FeaturedOnly {
		where = append(where, "m.featured")
	}
	if f.Category != "" && f.Category != "all" {
		where = append(where, fmt.Sprintf("m.category = $%d", argN))
		args = append(args, NormalizeCategory(f.Category))
		argN++
	}
	if f.AuthorAccountID != "" {
		where = append(where, fmt.Sprintf("m.author_account_id = $%d", argN))
		args = append(args, f.AuthorAccountID)
		argN++
	}
	if f.AuthorName != "" {
		where = append(where, fmt.Sprintf("LOWER(m.author_name) = LOWER($%d)", argN))
		args = append(args, f.AuthorName)
		argN++
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		where = append(where, fmt.Sprintf("(m.name ILIKE $%d OR m.summary ILIKE $%d OR m.description ILIKE $%d OR m.author_name ILIKE $%d)", argN, argN, argN, argN))
		args = append(args, "%"+q+"%")
		argN++
	}

	whereSQL := strings.Join(where, " AND ")

	var total int
	// Count query uses args[1:] shifted by 1. Let's reuse args with $1 unused by passing viewerAccountID as $1.
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM mods m WHERE `+whereSQL+` AND ($1 = $1)`, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	orderBy := "m.featured DESC, (m.subscribers * 3 + m.likes * 2 + m.downloads) DESC, m.created_at DESC"
	switch strings.ToLower(strings.TrimSpace(f.Sort)) {
	case "newest", "latest", "created", "updated":
		orderBy = "m.created_at DESC, m.id DESC"
	case "downloads":
		orderBy = "m.downloads DESC, m.subscribers DESC, m.id ASC"
	case "likes", "rating", "top":
		orderBy = "m.likes DESC, m.subscribers DESC, m.id ASC"
	case "name", "alpha":
		orderBy = "LOWER(m.name) ASC"
	}

	args = append(args, f.Limit, f.Offset)
	query := fmt.Sprintf(`
		SELECT %s
		FROM mods m
		LEFT JOIN user_prefs p ON p.mod_id = m.id AND p.account_id = $1
		WHERE %s
		ORDER BY %s
		LIMIT $%d OFFSET $%d
	`, modSelectCols, whereSQL, orderBy, argN, argN+1)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Mod
	for rows.Next() {
		m, err := scanMod(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// ListSubscribedMods returns mods subscribed by accountID.
func (s *Store) ListSubscribedMods(ctx context.Context, accountID string, limit, offset int) ([]Mod, int, error) {
	if accountID == "" {
		return nil, 0, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM user_prefs p
		JOIN mods m ON m.id = p.mod_id
		WHERE p.account_id = $1 AND p.subscribed AND NOT m.hidden
	`, accountID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+modSelectCols+`
		FROM user_prefs p
		JOIN mods m ON m.id = p.mod_id
		WHERE p.account_id = $1 AND p.subscribed AND NOT m.hidden
		ORDER BY p.updated_at DESC
		LIMIT $2 OFFSET $3
	`, accountID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Mod
	for rows.Next() {
		m, err := scanMod(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// SetPref updates a player's subscription/bookmark/like flags and syncs denormalized counts.
func (s *Store) SetPref(ctx context.Context, accountID string, modID int64, subscribed, bookmarked, liked *bool) (UserPref, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return UserPref{}, err
	}
	defer tx.Rollback(ctx)

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mods WHERE id = $1 AND NOT hidden)`, modID).Scan(&exists); err != nil {
		return UserPref{}, err
	}
	if !exists {
		return UserPref{}, ErrNotFound
	}

	cur := UserPref{AccountID: accountID, ModID: modID}
	_ = tx.QueryRow(ctx, `
		SELECT subscribed, bookmarked, liked FROM user_prefs WHERE account_id = $1 AND mod_id = $2
	`, accountID, modID).Scan(&cur.Subscribed, &cur.Bookmarked, &cur.Liked)

	if subscribed != nil {
		cur.Subscribed = *subscribed
	}
	if bookmarked != nil {
		cur.Bookmarked = *bookmarked
	}
	if liked != nil {
		cur.Liked = *liked
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO user_prefs (account_id, mod_id, subscribed, bookmarked, liked, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (account_id, mod_id) DO UPDATE SET
			subscribed = EXCLUDED.subscribed,
			bookmarked = EXCLUDED.bookmarked,
			liked = EXCLUDED.liked,
			updated_at = NOW()
	`, cur.AccountID, cur.ModID, cur.Subscribed, cur.Bookmarked, cur.Liked)
	if err != nil {
		return UserPref{}, err
	}

	_, err = tx.Exec(ctx, `
		UPDATE mods SET
			subscribers = (SELECT COUNT(*) FROM user_prefs WHERE mod_id = $1 AND subscribed),
			likes       = (SELECT COUNT(*) FROM user_prefs WHERE mod_id = $1 AND liked)
		WHERE id = $1
	`, modID)
	if err != nil {
		return UserPref{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return UserPref{}, err
	}
	return cur, nil
}

// IncrementDownload records a mod download.
func (s *Store) IncrementDownload(ctx context.Context, modID int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE mods SET downloads = downloads + 1 WHERE id = $1`, modID)
	return err
}

// CreateReport files a player report against a mod.
func (s *Store) CreateReport(ctx context.Context, modID int64, reporterAccountID, reason, details string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO reports (mod_id, reporter_account_id, reason, details)
		VALUES ($1, $2, $3, $4)
	`, modID, reporterAccountID, strings.TrimSpace(reason), strings.TrimSpace(details))
	return err
}

// ListReports returns moderation reports.
func (s *Store) ListReports(ctx context.Context, status string) ([]Report, error) {
	if status == "" {
		status = "open"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.id, r.mod_id, m.name, m.hidden, r.reporter_account_id, r.reason, r.details, r.status, r.created_at
		FROM reports r
		JOIN mods m ON m.id = r.mod_id
		WHERE ($1 = 'all' OR r.status = $1)
		ORDER BY r.created_at DESC
		LIMIT 200
	`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var r Report
		if err := rows.Scan(&r.ID, &r.ModID, &r.ModName, &r.ModHidden, &r.ReporterAccountID, &r.Reason, &r.Details, &r.Status, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResolveReport marks a report dismissed or hides the reported mod.
func (s *Store) ResolveReport(ctx context.Context, reportID int64, action string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var modID int64
	if err := tx.QueryRow(ctx, `SELECT mod_id FROM reports WHERE id = $1`, reportID).Scan(&modID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	newStatus := "dismissed"
	if action == "hide" {
		newStatus = "hidden"
		if _, err := tx.Exec(ctx, `UPDATE mods SET hidden = TRUE, updated_at = NOW() WHERE id = $1`, modID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE reports SET status = $2 WHERE id = $1`, reportID, newStatus); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetModHidden toggles moderation visibility of a mod.
func (s *Store) SetModHidden(ctx context.Context, modID int64, hidden bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE mods SET hidden = $2, updated_at = NOW() WHERE id = $1`, modID, hidden)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteMod removes a mod if owned by authorAccountID or called by a moderator.
func (s *Store) DeleteMod(ctx context.Context, modID int64, authorAccountID string, isMod bool) (Mod, error) {
	m, err := s.GetMod(ctx, modID, "")
	if err != nil {
		return Mod{}, err
	}
	if !isMod && (authorAccountID == "" || m.AuthorAccountID != authorAccountID) {
		return Mod{}, errors.New("forbidden")
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM mods WHERE id = $1`, modID); err != nil {
		return Mod{}, err
	}
	return m, nil
}

// SaveBnetSession persists a console mod session.
func (s *Store) SaveBnetSession(ctx context.Context, sess BnetSession) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO bnet_sessions (session_id, login_token, account_id, switch_pid, display_name, buid, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (session_id) DO UPDATE SET
			login_token = EXCLUDED.login_token,
			display_name = EXCLUDED.display_name,
			expires_at = EXCLUDED.expires_at
	`, sess.SessionID, sess.LoginToken, sess.AccountID, sess.SwitchPID, sess.DisplayName, sess.BUID, sess.ExpiresAt)
	return err
}

// GetBnetSession looks up an active console session by session_id.
func (s *Store) GetBnetSession(ctx context.Context, sessionID string) (BnetSession, error) {
	var out BnetSession
	err := s.pool.QueryRow(ctx, `
		SELECT session_id, login_token, account_id, switch_pid, display_name, buid, created_at, expires_at
		FROM bnet_sessions
		WHERE session_id = $1 AND expires_at > NOW()
	`, sessionID).Scan(&out.SessionID, &out.LoginToken, &out.AccountID, &out.SwitchPID, &out.DisplayName, &out.BUID, &out.CreatedAt, &out.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return BnetSession{}, ErrNotFound
	}
	return out, err
}

// GetBnetSessionByToken looks up an active console session by login_token.
func (s *Store) GetBnetSessionByToken(ctx context.Context, token string) (BnetSession, error) {
	var out BnetSession
	err := s.pool.QueryRow(ctx, `
		SELECT session_id, login_token, account_id, switch_pid, display_name, buid, created_at, expires_at
		FROM bnet_sessions
		WHERE login_token = $1 AND expires_at > NOW()
		ORDER BY created_at DESC LIMIT 1
	`, token).Scan(&out.SessionID, &out.LoginToken, &out.AccountID, &out.SwitchPID, &out.DisplayName, &out.BUID, &out.CreatedAt, &out.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return BnetSession{}, ErrNotFound
	}
	return out, err
}

// Stats returns site-wide summary counters.
func (s *Store) Stats(ctx context.Context) (SiteStats, error) {
	var st SiteStats
	err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(downloads), 0),
			COALESCE(SUM(subscribers), 0),
			COUNT(DISTINCT LOWER(author_name))
		FROM mods
		WHERE NOT hidden
	`).Scan(&st.Mods, &st.Downloads, &st.Subscribers, &st.Creators)
	return st, err
}

// EraseAccount removes all data owned by an OpenPak account (GDPR erasure).
func (s *Store) EraseAccount(ctx context.Context, accountID string) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	total := 0

	tag, err := tx.Exec(ctx, `DELETE FROM bnet_sessions WHERE account_id = $1`, accountID)
	if err != nil {
		return 0, err
	}
	total += int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `DELETE FROM user_prefs WHERE account_id = $1`, accountID)
	if err != nil {
		return 0, err
	}
	total += int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `DELETE FROM reports WHERE reporter_account_id = $1`, accountID)
	if err != nil {
		return 0, err
	}
	total += int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `DELETE FROM mods WHERE author_account_id = $1`, accountID)
	if err != nil {
		return 0, err
	}
	total += int(tag.RowsAffected())

	if _, err := tx.Exec(ctx, `
		UPDATE mods m SET
			subscribers = (SELECT COUNT(*) FROM user_prefs p WHERE p.mod_id = m.id AND p.subscribed),
			likes       = (SELECT COUNT(*) FROM user_prefs p WHERE p.mod_id = m.id AND p.liked)
	`); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return total, nil
}
