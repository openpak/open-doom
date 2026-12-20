# BDK v2 & UGC Mods v2 Protocol Reference

OpenDoom serves the Bethesda.net BDK v2 authentication and UGC Mods v2 HTTP endpoints used by **DOOM + DOOM II** (KEX engine, Switch Title ID `01008CB01E52E000`).

## Hosts

- `api.bethesda.net` — BDK v2 session authentication, account info, legal documents, geolocation, notifications.
- `ugcmods.bethesda.net` — UGC Mods v2 curated shelves, mod search/details, subscriptions, preferences, reports, and range-capable `.wad` & cover downloads.

## Response Envelope

Standard BDK v2 responses wrap payloads in:

```json
{
  "platform": {
    "code": 2000,
    "message": "success",
    "response": {}
  }
}
```

## Endpoints Implemented

| Method & Path | Purpose |
| --- | --- |
| `POST /session/external-login`, `/beam/accounts/external-login`, `/create-quick-account`, `/upgrade-token`, `/refresh-session` | Verifies Switch NSA JWT against `nx-baas` (`/internal/switch/identity` via `id_token`) and returns BDK v2 `ConvertInternalAuthResult` (`session_token`, `buid`, `username`, `time_to_expire`, `time_to_refresh`, `session_type`, `external_account`) |
| `GET /starcore/status`, `POST /log/v3/collect_logdata` | Service status check and telemetry sink |
| `GET /beam/accounts/v2/me`, `/accounts/v2/me` | Returns active player BUID, display name, and `account_type: "FULL"` |
| `GET /beam/legal_documents/required`, `/legal_documents/required` | Returns empty list so players enter Mods without legal prompts |
| `POST /beam/legal_documents/accept`, `/legal_documents/accept` | Returns `accepted: true` |
| `GET /notification/v1/system` | Returns empty notification list |
| `GET /ugcmods/v2/curated` | Returns featured & popular curated mod lists |
| `GET /ugcmods/v2/content` | Search/filter/paginate or batch-fetch (`content_ids=...`) mods |
| `GET /ugcmods/v2/content/{id}` | Full mod metadata including `content_versions` and download URL/hashes |
| `GET /ugcmods/v2/content/subscribe` | Returns mods subscribed by the player (synced with `doom.openpak.org`) |
| `GET /ugcmods/v2/content/me` | Returns mods uploaded by the player |
| `POST`/`PUT`/`DELETE /ugcmods/v2/content/{id}/preference` | Toggles `subscribed`, `bookmarked`, and `liked` flags |
| `POST /ugcmods/v2/content/{id}/reports` | Files a moderation report visible in `/admin/reports` |
| `POST /ugcmods/v2/stats/...` | Accepts client mod telemetry events |
| `GET /bnet-files/{id}/{filename}` | Range-capable (`206 Partial Content`) `.wad` binary download |
| `GET /bnet-media/{id}/{filename}` | Cover image download |
