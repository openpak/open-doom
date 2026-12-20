# Changelog

## Unreleased

### Added
- Initial OpenDoom service (`github.com/openpak/open-doom`) serving both the companion web portal (`https://doom.openpak.org`) and in-game Bethesda.net BDK v2 / UGC Mods v2 API (`api.bethesda.net`, `ugcmods.bethesda.net`) for DOOM + DOOM II.
- Automatic console authentication via `nx-baas` `/internal/switch/identity`, OpenPak SSO (`client="opendoom"`), WAD header/lump validation with retail IWAD SHA-1 blocklist, range-capable WAD streaming, seed directory importer, moderation report queue, and GDPR account erasure (`:9099`).
