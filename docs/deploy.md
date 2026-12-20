# Deploying OpenDoom

## Container & Ports

- Image: `ghcr.io/openpak/open-doom:latest`
- Internal HTTP listener: `:20164` (`OPENDOOM_HTTP_ADDR`)
- Internal GDPR erasure listener: `:9099` (`ERASE_ADDR`)
- Persistent volume: `/data` (`OPENDOOM_DATA_DIR`; subdirectories `wads/`, `media/`, optional `seed/`)

## Environment Variables

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `OPENDOOM_DATABASE_URL` | Yes | — | PostgreSQL connection URI (`open_doom` database) |
| `OPENDOOM_HTTP_ADDR` | No | `:20164` | HTTP listen address for web portal + in-game Mods API |
| `OPENDOOM_DATA_DIR` | No | `/data` | Persistent directory for `.wad` files and cover artwork |
| `OPENDOOM_SEED_DIR` | No | `/data/seed` | Optional directory of `*.json` open-license seed manifests imported on startup |
| `OPENDOOM_PUBLIC_URL` | No | — | Public portal URL (`https://doom.openpak.org`) |
| `OPENDOOM_WEBSITE_URL` | No | `https://openpak.org` | Public OpenPak website URL |
| `OPENDOOM_SSO_URL` | No | — | Internal OpenPak website SSO URL (`http://openpak-website:20010`) |
| `SSO_CLIENT_OPENDOOM_SECRET` | No | — | Shared secret for OpenPak SSO client `opendoom` |
| `OPENDOOM_SESSION_KEY` | No | — | >= 32-byte HMAC key signing web session cookies |
| `OPENDOOM_CSRF_SECRET` | No | — | HMAC key for web form CSRF tokens |
| `OPENDOOM_OPENVERSE_URL` | No | DOOM community URL | OpenVerse community link shown in the navbar/footer |
| `WEBSITE_ADMIN_ACCOUNT_IDS` | No | — | Comma-separated OpenPak account UUIDs with moderator access |
| `NX_BAAS_API_URL` | No | — | Internal `nx-baas` URL (`http://openpak-nx-baas:20070`) for Switch NSA JWT verification |
| `NX_INTERNAL_KEY` | No | — | Shared key for `nx-baas` `/internal/switch/identity` |
| `ACCOUNT_ERASE_KEY` | No | — | Shared Bearer secret for `DELETE /internal/accounts/{id}/data` |
| `ERASE_ADDR` | No | `:9099` | Internal erasure listener address |

## Routing

1. **In-game console traffic**: Configure `NX_DOOM_URL=http://openpak-open-doom:20164` on `nx-baas` and include `.api.bethesda.net` and `.ugcmods.bethesda.net` in the Switch redirect profile.
2. **Public web portal**: Forward `https://doom.openpak.org` to `http://127.0.0.1:20164` (via hostnet bridge -> `openpak-open-doom:20164`).
3. **Health check**: `GET /healthz` returns `200 {"ok":true,"service":"open-doom"}` when PostgreSQL is reachable.
