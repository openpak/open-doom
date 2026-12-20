# OpenDoom

Community WAD mod portal (`https://doom.openpak.org`) and in-game Bethesda.net BDK v2 / UGC Mods v2 backend for **DOOM + DOOM II** on OpenPak.

## Features

- **In-game Mods browser & downloads (`api.bethesda.net` / `ugcmods.bethesda.net`)** — Switch players sign in automatically using their OpenPak Switch NSA JWT via `nx-baas` (`/internal/switch/identity`), browse curated and community WADs, subscribe, and download `.wad` files over range-capable HTTP (`Accept-Ranges: bytes` / `206 Partial Content`).
- **Companion web portal (`https://doom.openpak.org`)** — Sign in with OpenPak SSO (`client="opendoom"`), browse/search/filter mods, subscribe/like (synced directly to in-game DOOM + DOOM II), upload community `.wad` files (up to 100 MiB, with WAD header/directory validation and commercial retail IWAD hash rejection), and moderate player reports.
- **Seeded open-license catalog** — Automatically imports open-license WAD manifests from `OPENDOOM_SEED_DIR` (`/data/seed` by default) on startup.
- **GDPR account erasure** — Exposes `DELETE /internal/accounts/{account_id}/data` on `:9099` (`ERASE_ADDR`), authenticated with `ACCOUNT_ERASE_KEY`.

## Architecture

- Port `20164`: Combined HTTP listener serving both the web portal (`doom.openpak.org`) and forwarded console BDK v2 / UGC Mods v2 traffic (`api.bethesda.net`, `ugcmods.bethesda.net`, forwarded from `nx-baas` via `NX_DOOM_URL`).
- Port `9099`: Internal GDPR account erasure listener.
- Storage: PostgreSQL (`mods`, `user_prefs`, `reports`, `bnet_sessions`) + persistent disk directory (`OPENDOOM_DATA_DIR`, default `/data`) storing validated `.wad` binaries and cover images.

## Documentation

- [Deployment & Environment Variables](docs/deploy.md)
- [BDK v2 & UGC Mods v2 Protocol Reference](docs/protocol.md)
- [Changelog](CHANGELOG.md)

## Development

```bash
GOWORK=off go vet ./...
GOWORK=off go test -race ./...
```

## License

AGPL-3.0 — see [LICENSE](LICENSE).
