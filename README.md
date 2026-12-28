<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/gamarr-lockup-dark.svg">
    <img alt="Gamarr" src="docs/brand/gamarr-lockup-light.svg" width="420">
  </picture>
</p>

<h3 align="center">The missing *arr for games.</h3>

<p align="center">
  <a href="https://github.com/JeremiahM37/gamarr/actions/workflows/test.yml"><img alt="Build &amp; Test" src="https://github.com/JeremiahM37/gamarr/actions/workflows/test.yml/badge.svg"></a>
  <a href="https://github.com/JeremiahM37/gamarr/releases"><img alt="Release" src="https://img.shields.io/github/v/release/JeremiahM37/gamarr?include_prereleases"></a>
  <img alt="Go" src="https://img.shields.io/github/go-mod/go-version/JeremiahM37/gamarr">
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/badge/License-MIT-yellow.svg"></a>
  <a href="https://github.com/JeremiahM37/gamarr/pkgs/container/gamarr"><img alt="Docker image" src="https://img.shields.io/badge/docker-ghcr.io-2496ED?logo=docker&amp;logoColor=white"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> &middot;
  <a href="#features">Features</a> &middot;
  <a href="#configuration">Configuration</a> &middot;
  <a href="https://github.com/JeremiahM37/gamarr/releases">Releases</a> &middot;
  <a href="CONTRIBUTING.md">Contributing</a>
</p>

Self-hosted game and ROM search, download, and library manager.

Gamarr searches across all configured indexers (Torznab proxies, direct-download archive listings, web-scrape sources, and Minerva Archive browse listings) in parallel for 24 platforms. Results are scored for safety and quality, downloads are managed through your choice of torrent or Usenet client, and files are automatically organized into your game vault and ROM library.

Single ~17MB Go binary, no runtime dependencies — **~9MB RSS idle** in a real homelab[^1], typically 10-30× lower than other self-hosted game library / ROM tools. Comfortable on a Pi or any thermally-constrained mini-PC.

[^1]: Measured on the current main in an LXC on Debian 12 (Mar 2026). Reference: ROMM ≈ 320MB, GameVault backend ≈ 157MB on the same host.

![Gamarr library view — game cards across PC, NES, SNES, GBA and Genesis with platform badges, file sizes, and RomM/GameVault links](docs/screenshot.png)

## Quick Start

### Docker (recommended)

```yaml
services:
  gamarr:
    image: ghcr.io/jeremiahm37/gamarr:latest
    container_name: gamarr
    ports:
      - "5001:5001"
    volumes:
      # One mount spanning the download directory and the library, so hardlink
      # imports work. Gamarr's defaults live under /data: the database in
      # /data/gamarr, downloads in /data/incoming, the library in /data/vault
      # and /data/roms. See "Hardlink import: volume layout" below before
      # splitting this into a volume per directory.
      - /srv/gamarr:/data
    environment:
      - PROWLARR_URL=http://prowlarr:9696
      - PROWLARR_API_KEY=your-prowlarr-api-key
      - QB_URL=http://qbittorrent:8080
      - QB_USER=admin
      - QB_PASS=changeme
      # qBittorrent >= 5.2 can issue an API key instead. When set it replaces
      # user/pass, so leave it out entirely rather than blank:
      # - QB_API_KEY=qbt_your-api-key
      # Optional, for Vimm downloads behind Turnstile:
      # - FLARESOLVERR_URL=http://flaresolverr:8191
      # - FLARESOLVERR_MAX_TIMEOUT=55000
      # - FLARESOLVERR_TABS_TILL_VERIFY=74
    restart: unless-stopped
```

```bash
docker compose up -d
```

Open `http://localhost:5001`.

#### Docker images

Images are published to the GitHub Container Registry at
[`ghcr.io/jeremiahm37/gamarr`](https://github.com/JeremiahM37/gamarr/pkgs/container/gamarr).
The registry is public — pulling needs no login.

| Tag | Points at | Use it when |
|-----|-----------|-------------|
| `latest` | the newest release | you want the current stable build |
| `vX.Y.Z` | that release, forever | you want a pin that never moves |
| `edge` | the current `main` | you want unreleased fixes and can take churn |

```bash
docker pull ghcr.io/jeremiahm37/gamarr:latest
```

Every image is a multi-arch manifest covering `linux/amd64` and `linux/arm64`,
so the same tag works on x86 hosts and on a Raspberry Pi 4/5 or Apple-silicon
Docker Desktop — the daemon picks the right one. (Releases up to and including
`v1.3.0` predate multi-arch support and are amd64-only. `edge` and every release
after `v1.3.0` carry both architectures.)

#### Building from source instead

The prebuilt image is the supported path; build locally only if you are
modifying Gamarr. Swap the `image:` line above for `build: .` from a clone of
this repo, or:

```bash
docker build -t gamarr:local .
```

### Binary

```bash
# Build
go build -o gamarr ./cmd/gamarr/

# Configure
export PROWLARR_URL=http://localhost:9696
export PROWLARR_API_KEY=your-prowlarr-api-key
export QB_URL=http://localhost:8080
# ... set other env vars as needed

# Run
./gamarr
```

Open `http://localhost:5001` in your browser.


## Features

### Search and Discovery

- **Pluggable indexer registry** -- driver kinds (Torznab proxy, DDL archive listing, web-scrape, Minerva browse listing) loaded at runtime from an embedded JSON registry; optionally overrideable via `GAMARR_SOURCES_URL` / `GAMARR_SOURCES_PATH`
- **Minerva Archive** -- loads the per-system browse page (every title on that console), caches it for an hour, and matches locally. Hits use the shared console archive magnet; Gamarr selects the matching ROM via qBittorrent file priorities. Ranked above Prowlarr.
- **52 gaming platforms** -- PC, Switch, PS1-PS4, PSP, PS Vita, Xbox, Xbox 360, Wii, Wii U, GameCube, N64, (S)NES, the Game Boy family, DS, 3DS, Sega 8-bit to Dreamcast, PC Engine, Neo Geo, Atari, and more, filed into RomM-compatible folders (see [Supported Platforms](#supported-platforms))
- **Search scoring** -- composite 0-100 score based on title match, platform relevance, seeder count, file size, and safety analysis
- **Safety scoring** -- analyzes file names, sizes, and scene group trust to detect malware, crack-only uploads, and suspicious downloads
- **Duplicate detection** -- search results show an `in_library` flag when a game already exists in your library
- **Release calendar** -- browse upcoming and recently released games via RAWG.io API integration

### Quality Control

- **Quality profiles** -- rank sources by preference, enable auto-upgrade when a better release appears
- **Release profiles** -- preferred and excluded words to filter and boost search results
- **Blocklist** -- failed or unwanted releases are auto-added, filtered from future results

### Downloads

- **5 download clients** -- qBittorrent, Transmission, Deluge (torrents), SABnzbd and NZBGet (Usenet/NZB)
- **Download monitoring** -- real-time progress tracking with auto-organize on completion
- **Retry and recovery** -- configurable retry attempts with backoff, orphan torrent recovery on startup
- **Archive extraction** -- auto-extract 7z, zip, and rar archives after download

### Library Management

- **SQLite-backed library** with platform tagging, search, and pagination
- **Tags** -- create and assign tags for custom organization
- **Rename on import** -- configurable pattern (e.g., `{title} ({platform}).{ext}`), scene tag cleanup
- **File organization** -- auto-sort ROMs by platform directory, PC games to vault
- **Manual import** -- scan directories and import existing files
- **Import/export** -- JSON and CSV for library, wishlist, and requests
- **Backup and restore** -- full database backup with admin-only access

### Requests and Wishlist

- **Request workflow** -- pending, approved, searching, downloading, completed states
- **Wishlist** -- save wanted games, track availability
- **Scheduled searches** -- automatic wishlist searches with configurable interval, auto-download best match

### Notifications

- **In-app notifications** -- unread count, mark read, per-event tracking
- **Webhooks** -- Discord and generic webhook support with per-event filtering
- **Event types** -- download complete, request approved/completed/failed

### Integrations

- **RAWG.io metadata** -- cover art, descriptions, ratings, release dates
- **GameVault** -- link library items to your GameVault server
- **RomM** -- link library items to your RomM instance
- **ClamAV** (optional) -- scan downloaded files for malware

### Administration

- **Multi-user auth** -- session-based login with API key support (`X-Api-Key` header), TOTP, and OIDC/SSO
- **Sign-in UI** -- the web UI prompts for credentials whenever auth is configured, and re-prompts when a session expires
- **Admin dashboard** -- system overview, user management, connection tests
- **Rate limiting** -- per-category limits (login, search, download, general API)
- **Security headers** -- request size limits, CORS, standard hardening
- **Prometheus metrics** at `/metrics`
- **AI monitor** (optional) -- Ollama/OpenAI-powered download analysis and auto-fix suggestions

### Technical

- **Single static binary** -- ~17 MB on disk, ~9 MB RSS idle, zero CGO, pure-Go SQLite (`modernc.org/sqlite`)
- **Prebuilt Docker image** -- minimal Alpine image with p7zip, published to GHCR for `linux/amd64` and `linux/arm64`; no local build required
- **Mobile-responsive UI** -- Tailwind CSS, dark theme, platform filters
- **43 automated end-to-end tests**

## Supported Platforms

Every platform lives in one table, `internal/platform/registry.go`. Category mapping, extension detection, title hints, `metadata.json` names, size scoring, RAWG ids, Torznab routing and the UI's platform list are all derived from it, so adding a platform is a one-entry change. The slug is the [RomM](https://github.com/rommapp/romm) folder name: ROMs are filed under `GAMES_ROMS_PATH/<slug>/`, and PC games go to the GameVault vault.

| Platform | Slug | Indexer categories | Myrient | Minerva | Vimm |
|----------|------|--------------------|---------|---------|------|
| PC | `pc` | 4000, 4050, 100010 | -- | -- | -- |
| NES | `nes` | -- | Yes | Yes | Yes |
| Famicom Disk System | `fds` | -- | -- | -- | -- |
| SNES | `snes` | -- | Yes | Yes | Yes |
| Satellaview | `satellaview` | -- | -- | -- | -- |
| Nintendo 64 | `n64` | -- | Yes | Yes | Yes |
| GameCube | `ngc` | 100046 | Yes | Yes | Yes |
| Wii | `wii` | 1030, 1060, 100044 | Yes | Yes | Yes |
| Wii U | `wiiu` | 1130 | -- | Yes | -- |
| Switch | `switch` | 100082 | -- | -- | -- |
| Game & Watch | `g-and-w` | -- | -- | -- | -- |
| Game Boy | `gb` | -- | Yes | Yes | Yes |
| Game Boy Color | `gbc` | -- | Yes | Yes | Yes |
| Game Boy Advance | `gba` | -- | Yes | Yes | Yes |
| Virtual Boy | `virtualboy` | -- | -- | -- | -- |
| Nintendo DS | `nds` | 1010, 100045 | Yes | Yes | Yes |
| Nintendo 3DS | `3ds` | 1110, 100072 | Yes | Yes | -- |
| PS1 | `psx` | 100015 | Yes | Yes | Yes |
| PS2 | `ps2` | 100011 | Yes | Yes | Yes |
| PS3 | `ps3` | 1080, 100043 | Yes | Yes | Yes |
| PS4 | `ps4` | 1180, 100077 | -- | -- | -- |
| PSP | `psp` | 1020, 100012 | Yes | Yes | Yes |
| PS Vita | `psvita` | 1120 | -- | Yes | -- |
| Xbox | `xbox` | 1040, 100013 | Yes | Yes | Yes |
| Xbox 360 | `xbox360` | 1050, 100014 | Yes | Yes | Yes |
| SG-1000 | `sg1000` | -- | Yes | -- | -- |
| Master System | `sms` | -- | -- | -- | -- |
| Sega Genesis / Mega Drive | `genesis` | -- | Yes | Yes | Yes |
| Sega CD | `segacd` | -- | -- | -- | -- |
| Sega 32X | `sega32` | -- | -- | -- | -- |
| Sega Saturn | `saturn` | -- | Yes | Yes | Yes |
| Dreamcast | `dc` | 100016 | Yes | Yes | Yes |
| Game Gear | `gamegear` | -- | -- | -- | -- |
| Sega Pico | `sega-pico` | -- | -- | -- | -- |
| PC Engine / TurboGrafx-16 | `tg16` | -- | -- | -- | -- |
| PC Engine CD / TurboGrafx-CD | `turbografx-cd` | -- | -- | -- | -- |
| PC-98 | `pc98` | -- | -- | -- | -- |
| Neo Geo AES/MVS | `neogeoaes` | -- | -- | -- | -- |
| Neo Geo CD | `neo-geo-cd` | -- | -- | -- | -- |
| Neo Geo Pocket / Color | `ngp` | -- | -- | -- | -- |
| Atari 2600 | `atari2600` | -- | -- | Yes | -- |
| Atari 5200 | `atari5200` | -- | -- | -- | -- |
| Atari 7800 | `atari7800` | -- | -- | -- | -- |
| Atari Lynx | `lynx` | -- | -- | -- | -- |
| ColecoVision | `colecovision` | -- | -- | -- | -- |
| Vectrex | `vectrex` | -- | -- | -- | -- |
| 3DO | `3do` | -- | -- | -- | -- |
| Philips CD-i | `cdi` | -- | -- | -- | -- |
| WonderSwan / Color | `wonderswan-color` | -- | -- | -- | -- |
| MSX | `msx` | -- | -- | -- | -- |
| Commodore 64 | `c64` | -- | -- | -- | -- |
| Amiga | `amiga` | -- | -- | -- | -- |
| DOS | `dos` | -- | -- | -- | -- |

Arcade is deliberately not a platform: MAME sets are tied to an emulator version and cannot be filed reliably. Current-generation consoles are out of scope.

**How a download finds its platform**

- **Categories.** A result tagged with a category in the table is that platform. Every platform is advertised to Torznab consumers (anything without its own Newznab subcategory goes out as Console/Other).
- **Search context.** Most trackers and Usenet indexers have no category for retro systems, so their releases arrive as `Console`, `Console/Other`, an unmapped tracker category, or nothing. When a search is filtered to a platform, those results are kept and filed under the platform searched for. A result whose categories positively name something else (another platform, PC, Movies, TV, ...) is dropped from that search.
- **Files.** When a job has no platform, the downloaded files decide it: ROM extensions unique to one platform (`.gbc`, `.sms`, `.pce`, `.a78`, `.adf`, ...), including files inside a `.zip`, and failing that the release name. As a sanity check, a console job whose files include none of its platform's formats but whose ROM extensions plainly belong to another platform is refiled there (a platform chosen by hand with the Organize button is left alone). Disc formats shared by many systems (`.iso`, `.chd`, `.cue`, `.bin`) and formats that overlap ordinary files (`.md`, `.vb`, `.crt`) never decide a platform on their own. Those ROMs need a platform selection or a recognized title hint. Library scans retain small retro ROMs; empty files are skipped.

## Configuration

All configuration is via environment variables.

### Server

| Variable | Default | Description |
|----------|---------|-------------|
| `GAMARR_PORT` | `5001` | HTTP listen port |
| `DATA_DIR` | `/data/gamarr` | Data directory (SQLite DB, settings) |
| `METRICS_ENABLED` | `true` | Enable Prometheus metrics endpoint |
| `AUTH_USERNAME` | | Admin username (enables auth when set) |
| `AUTH_PASSWORD` | | Admin password |
| `API_KEY` | | API key for programmatic access (`X-Api-Key` header or `?apikey=`) |
| `GAMARR_TRUSTED_PROXIES` | | Comma-separated IPs/CIDRs of your reverse proxy, whose `X-Forwarded-For` tells visitors apart. Set it behind any proxy, or everyone behind it shares one login rate limit |

Auth is off until one of `AUTH_USERNAME`/`AUTH_PASSWORD`, `API_KEY`, or a registered
user exists. With any of them set, the UI shows a sign-in form on load.

On an instance that is already protected this way, creating the **first** user
account requires credentials — an admin session or the API key. Only a wholly
unconfigured instance can be claimed anonymously. To move from `AUTH_USERNAME`
to multi-user accounts, sign in with the legacy password first, then register.

Importing files already on the server (`/api/import/scan`, `/api/import/files`),
retrying or cancelling jobs in bulk (`/api/admin/bulk/retry`, `/api/admin/bulk/cancel`) and
managing webhooks need an admin account.

### Sources Registry

The active indexer list (base URLs, per-platform path mappings) is loaded at startup from, in order: `GAMARR_SOURCES_PATH`, `GAMARR_SOURCES_URL`, or an embedded fallback. Legacy per-source env vars below continue to take precedence over registry values.

| Variable | Default | Description |
|----------|---------|-------------|
| `GAMARR_SOURCES_URL` | | URL of a JSON sources registry; fetched at startup, falls back to embedded default if unreachable |
| `GAMARR_SOURCES_PATH` | | Local path to a sources registry JSON file; takes precedence over URL |
| `MYRIENT_URL` | | Override base URL of the DDL archive-listing source |
| `VIMM_URL` | | Override base URL of the web-scrape source |
| `VIMM_MIN_INTERVAL_SEC` | `5` | Minimum gap between outbound Vimm requests. Searches and download-page fetches share one gate, so a wishlist run cannot stampede the vault. `0` disables spacing |
| `VIMM_RATE_LIMIT_DEFAULT_SEC` | `60` | Backoff applied when Vimm answers `429` without a usable `Retry-After` header. A `Retry-After` that is present is honoured instead, capped at 15 minutes |
| `SCHEDULER_ITEM_INTERVAL_SEC` | `5` | Gap between wishlist items in a scheduled run |
| `MINERVA_URL` | | Override base URL of the Minerva Archive search source |

### Search Sources

| Variable | Default | Description |
|----------|---------|-------------|
| `PROWLARR_URL` | `http://prowlarr:9696` | Prowlarr URL |
| `PROWLARR_API_KEY` | | Prowlarr API key |
| `PROWLARR_GAME_INDEXERS` | *(auto)* | Comma-separated indexer IDs to search. Unset means every enabled indexer that advertises game categories (see [Prowlarr indexers](#prowlarr-indexers)) |
| `RAWG_API_KEY` | | RAWG.io API key (enables metadata, calendar) |
| `FLARESOLVERR_URL` | | Optional FlareSolverr API base URL, for example `http://flaresolverr:8191` |
| `FLARESOLVERR_MAX_TIMEOUT` | `55000` | Maximum FlareSolverr solve time in milliseconds (`20000`–`55000`) |
| `FLARESOLVERR_TABS_TILL_VERIFY` | `74` | Tab presses used by FlareSolverr 3.5.0+ to focus Vimm's Turnstile verification control on a system whose letter index links every letter; Gamarr presses one fewer for each letter without games (`1`–`1000`) |

#### Vimm downloads with FlareSolverr

Vimm's Lair now gates its download form behind Cloudflare Turnstile, a
browser check that withholds the media ID from a normal HTTP request. Gamarr
can optionally ask a separately deployed FlareSolverr instance for the
rendered vault page. It extracts the media ID from that page, then uses the
existing direct-download path; the game file itself does not pass through
FlareSolverr.

Install FlareSolverr using its
[official Docker instructions](https://github.com/FlareSolverr/FlareSolverr#docker).
When both apps run in Docker, attach them to the same Docker network; a Compose
service named `flaresolverr` is then reachable from Gamarr at
`http://flaresolverr:8191`.

Use FlareSolverr 3.5.0 or newer. Set `FLARESOLVERR_URL` and, optionally,
`FLARESOLVERR_MAX_TIMEOUT` and `FLARESOLVERR_TABS_TILL_VERIFY`, then restart
Gamarr. The URL may be either the service base (such as
`http://flaresolverr:8191`) or its `/v1` endpoint. Gamarr calls FlareSolverr only
after it recognizes Vimm's Turnstile page. Each gated page gets a temporary
browser session. If FlareSolverr reports a stale-element error after Turnstile
submits, Gamarr retrieves the navigated page in the same session and then
destroys that session, including on error paths. The default is `74` tab
presses, which reaches the checkbox on a system whose letter index (#, A–Z)
links every letter. The gate page shows a letter without games as plain text,
which takes no Tab stop, so Gamarr presses one fewer for each such letter
(GameCube has no Q games: 73). Because focus order is layout-dependent,
override it when Vimm's page changes. The timeout defaults to its `55000` ms maximum; overrides down to the
`20000` ms minimum are accepted.
Use **Settings → Connection Tests → FlareSolverr** to verify the configured
service is reachable.

FlareSolverr support is best-effort: an interactive CAPTCHA can still time out.
When FlareSolverr is disabled or cannot return the vault page, the Vimm download
fails with an actionable error and counts against source health. After three
consecutive failures, the scheduler skips Vimm in favour of another deliverable
result.

#### Prowlarr indexers

Gamarr asks Prowlarr which of its indexers carry games — every enabled one
advertising a category in the Newznab game ranges (1000–1999 Console, 4000–4999
PC, including subcategories) — and searches those. Nothing to configure.

Set `PROWLARR_GAME_INDEXERS` to a comma-separated list of indexer IDs only to
narrow that set: to skip a slow tracker, or one you would rather query by hand.
IDs in the list that the instance does not have are logged and skipped rather
than searched, because Prowlarr numbers indexers in the order each user added
them — an ID copied from another install points at a different tracker, or at
none, and a search of an indexer that does not exist returns HTTP 200 with an
empty list rather than an error.

Search results name the indexers that were queried, so an empty result set
shows whether the right trackers were consulted.

### Download Clients

| Variable | Default | Description |
|----------|---------|-------------|
| `QB_URL` | `http://qbittorrent:8080` | qBittorrent Web UI URL |
| `QB_USER` | `admin` | qBittorrent username (cookie auth) |
| `QB_PASS` | | qBittorrent password (cookie auth) |
| `QB_API_KEY` | | qBittorrent ≥ 5.2 Bearer API key; when set, used instead of user/pass |
| `QB_SAVE_PATH` | `/data/incoming/` | Download save path |
| `QB_CATEGORY` | `games` | Torrent category. Gamarr only ever enumerates torrents in this category, so a dedicated one keeps it clear of everything else in the client |
| `TRANSMISSION_URL` | | Transmission RPC URL |
| `TRANSMISSION_USER` | | Transmission username |
| `TRANSMISSION_PASS` | | Transmission password |
| `DELUGE_URL` | | Deluge Web UI URL |
| `DELUGE_PASS` | | Deluge password |
| `SABNZBD_URL` | | SABnzbd URL |
| `SABNZBD_API_KEY` | | SABnzbd API key |
| `SABNZBD_CATEGORY` | `games` | NZB download category |
| `NZBGET_URL` | | NZBGet URL (for example `http://nzbget:6789`) |
| `NZBGET_USER` | | NZBGet control username |
| `NZBGET_PASS` | | NZBGet control password |
| `NZBGET_CATEGORY` | `games` | NZB download category |

Configure either SABnzbd or NZBGet for NZB downloads. If both are configured, SABnzbd is used first to preserve existing deployments.

### Library and Organization

| Variable | Default | Description |
|----------|---------|-------------|
| `GAMES_VAULT_PATH` | `/data/vault` | PC game storage directory |
| `GAMES_ROMS_PATH` | `/data/roms` | ROM storage directory |
| `RENAME_ENABLED` | `false` | Rename files on import |
| `RENAME_PATTERN` | `{title} ({platform}).{ext}` | Rename pattern |
| `GAMEVAULT_URL` | | GameVault server URL |
| `ROMM_URL` | | RomM server URL |
| `HACKS_SUFFIX_ROUTING` | `false` | File ROM hacks and fan translations under `<slug>-hacks` instead of `<slug>` (e.g. `snes-hacks`). A release or file name counts as a hack when it carries a GoodTools-style `[h...]` tag, a `[T+...]`/`[T-...]` translation tag, `(Hack)`, or the word "hack" |

### Notifications

| Variable | Default | Description |
|----------|---------|-------------|
| `WEBHOOK_URL` | | Default webhook URL |
| `WEBHOOK_TYPE` | `generic` | Webhook type (`discord`, `generic`) |

### Downloads

| Variable | Default | Description |
|----------|---------|-------------|
| `IMPORT_MODE` | `move` | How finished torrents enter the library: `move`, `hardlink`, `symlink`, `copy` (see [Import modes](#import-modes)) |
| `IMPORT_HARDLINK_FALLBACK` | `error` | What a hardlink import does when source and library are on different filesystems: `error`, `copy`, `symlink`, `move` |
| `REMOVE_TORRENT_AFTER_IMPORT` | `false` | Remove the torrent from the client once imported (never deletes the data under a source-preserving mode) |
| `EXTRACT_ARCHIVES` | `false` | Extract the archives a ROM import brings in. Only that import's own files are opened; the contents appear beside the archive in `<name>.extracted/` once complete, with any symlinks dropped |
| `EXTRACT_EXTENSIONS` | `zip,7z,rar` | Archive types extraction opens. Leave `zip` out to keep zipped ROMs zipped for emulators that read them as they are |
| `EXTRACT_DELETE_ARCHIVE` | `false` | Delete an archive once its contents are in place. The contents then take the archive's name (`Game (USA).7z` becomes the folder `Game (USA)`) |
| `VAULT_ARCHIVE_ENABLED` | `false` | Write each PC game into the vault as a single tar so GameVault indexes it as one game |
| `FILE_LIST_SCAN_ENABLED` | `true` | Block a download whose file names carry a dangerous extension. Set `false` if your sources legitimately ship `.bat`/`.cmd` next to the payload |
| `MAX_RETRIES` | `2` | Download retry attempts |
| `RETRY_BACKOFF_SECONDS` | `60` | Seconds between retries |

### Import modes

By default Gamarr **moves** finished content into the library. That empties the
download client's completed directory, so the torrent stops seeding — on a
private tracker that costs ratio and can earn a hit-and-run penalty.

Set `IMPORT_MODE` (or change it under **Settings → Options** at runtime) to keep
seeding:

| Mode | Library entry | Source | Extra disk |
|------|---------------|--------|-----------|
| `move` (default) | the files themselves | gone — seeding stops | none |
| `hardlink` | a second name for the same data | untouched, keeps seeding | none |
| `symlink` | a link to the download | untouched, keeps seeding | none |
| `copy` | an independent copy | untouched, keeps seeding | 2× the release |

**Hardlink is the one to pick.** It costs no extra disk, and the library entry
survives even after the torrent is removed from the client. Its one requirement
is that the download directory and the library be reachable through the **same
mount** — see the volume layout section below, because in Docker "same
filesystem" is not enough.

If they are not, a hardlink import fails with a message naming the two paths
instead of silently doing something else. Set `IMPORT_HARDLINK_FALLBACK=copy`
(or `symlink`, or `move`) if you would rather it degrade automatically.

#### Hardlink import: volume layout

Selecting `hardlink` in **Settings → Options** runs a real trial link between
the download directory and the library and reports the result underneath the
setting, so a layout that cannot hardlink is visible immediately rather than at
import time. The same check runs at startup and logs a warning.

Two things have to be true, and Docker's usual volume layout breaks both.

**1. One mount, not two.** This looks correct and does not work:

```yaml
volumes:
  - /data/downloads/games:/data/incoming    # separate mount
  - /data/games/library:/data/vault         # separate mount
```

Both paths can be on one filesystem — the same disk, the same pool, `stat`
even reports the same device for each — and `ln` still fails with
`Cross-device link`. The kernel refuses hardlinks across *mount points*, which
two bind mounts are, however they are backed. Mount the common parent once
instead:

```yaml
volumes:
  - /data:/data          # one mount spanning downloads and library
```

**2. Gamarr's paths must match the download client's.** There is no remote path
mapping (the equivalent of Sonarr/Radarr's Remote Path Mappings). Whatever
qBittorrent reports as a torrent's content path is used verbatim, so it has to
resolve to the same content inside the Gamarr container — mount the same parent
at the same place in both containers. Mounting the download directory at
`/data/incoming` in Gamarr while the client calls it `/data/downloads/games`
breaks imports even before hardlinks enter into it.

The single-parent layout above satisfies both at once.

Under a source-preserving mode Gamarr leaves the torrent in the client so it
keeps seeding. `REMOVE_TORRENT_AFTER_IMPORT=true` still removes it if you want
that, but never deletes the data the library points at.

Two paths always move, whatever the mode is set to: direct downloads and Usenet
downloads. Gamarr fetched those itself and nothing is seeding them, so leaving a
staging copy behind would only leak disk.

### AI Monitor (optional)

| Variable | Default | Description |
|----------|---------|-------------|
| `AI_MONITOR_ENABLED` | `false` | Enable AI-powered download monitoring |
| `AI_PROVIDER` | `ollama` | AI provider (`ollama`, `openai`) |
| `AI_API_URL` | `http://localhost:11434/v1` | AI API endpoint |
| `AI_MODEL` | `llama3.2` | Model name |
| `AI_MONITOR_INTERVAL` | `300` | Analysis interval in seconds |
| `AI_AUTO_FIX` | `true` | Automatically apply AI suggestions |

### ClamAV (optional)

| Variable | Default | Description |
|----------|---------|-------------|
| `CLAMAV_CONTAINER` | `clamav` | ClamAV Docker container name |
| `CLAMAV_SOCKET` | `/run/clamav/clamd.sock` | ClamAV socket path |

## Architecture

Single static binary, zero CGO dependencies, pure-Go SQLite via `modernc.org/sqlite`.

```
cmd/gamarr/main.go              Entry point
internal/
  config/                        Environment variable configuration
  db/                            SQLite persistence + migrations
  models/                        Core types (games, downloads, requests, notifications)
  api/                           HTTP handlers + chi router + auth + rate limiting
  search/                        Source drivers (Torznab, DDL archive, web-scrape, Minerva)
  sources/                       Runtime sources registry (embedded defaults + loader)
  download/                      Download manager (qBit, Transmission, Deluge, Usenet, DDL)
  sabnzbd/                       SABnzbd client
  nzbget/                        NZBGet JSON-RPC client
  safety/                        Safety scoring engine
  scheduler/                     Scheduled wishlist searches
  monitor/                       AI-powered download monitoring
  metadata/                      RAWG.io API client
  organize/                      File organization and rename
  platform/                      Platform definitions, detection, category mapping
  qbit/                          qBittorrent API client
  webhook/                       Discord + generic webhook delivery
web/
  embed.go                       go:embed of the UI into the binary
  index.html                     Single-page web UI markup
  static/js/app.js               UI logic (strict-CSP event delegation)
  static/js/vendor/tailwind.js   Vendored Tailwind runtime (no CDN)
  static/css/app.css             Custom styles
e2e/
  conftest.py                    Hermetic Playwright harness (stubbed services)
  test_user_journey.py           Browser e2e: search, download, library, wishlist
tests/
  e2e_test.py                    43 end-to-end API tests
Dockerfile                       Multi-stage Alpine build
```

## Testing

```bash
# Run tests (requires a running Gamarr instance)
cd tests
python e2e_test.py
```

## License

MIT

## Disclaimer

This software is provided for **educational and personal use only**. Users are responsible for ensuring their use complies with all applicable laws and regulations in their jurisdiction. The developers do not condone or encourage copyright infringement or any illegal activity. This tool does not host, store, or distribute any copyrighted content, and ships with no built-in catalog of indexers -- the list of endpoints to query comes from a user-overridable registry.
