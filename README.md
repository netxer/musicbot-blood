# Discord Music Bot (Go)

A Go Discord music bot supporting **Spotify Connect** (via the official **Spotify Web Playback SDK** with headless `google-chrome-stable` + Widevine CDM on `Xvfb`), **SoundCloud** playback, and automatic **YouTube link metadata matching** (bridging YouTube tracks/playlists and search queries to Spotify first, with SoundCloud fallback) over isolated per-server `PulseAudio` sinks, streaming real-time **Opus** audio with Discord **DAVE** end-to-end voice encryption (`disgo` + `dave-go`).

## Features

- **Spotify Connect (Web Playback SDK + Widevine DRM)**: Each Discord user can link their own Spotify Premium account via `/link` (OAuth2 tokens are stored per user under `/data/users/<discord_user_id>/oauth.json` and automatically refreshed). Uses Google Chrome's bundled Widevine CDM rather than legacy `go-librespot` eSDK v1 raw AES keys, so newly created and non-grandfathered Spotify Premium accounts work normally.
- **SoundCloud playback & YouTube link auto-matching (`yt-dlp` + `ffmpeg`)**: Queue SoundCloud tracks/sets, plain-text search queries, or YouTube links/playlists (expanded up to **50 tracks**, including multi-song YouTube album/mix videos with chapters or timestamped tracklists). YouTube audio is never streamed directly — YouTube video and playlist metadata is extracted over HTTP, cleaned, and automatically matched to **Spotify** first (when linked) with automatic **SoundCloud** fallback (or directly to SoundCloud in Spotify-free mode). SoundCloud streams include **`-14 LUFS`** loudness normalization (`loudnorm`) and cached direct stream URL fast-start with background pre-warming.
- **Spotify-free `/join`**: `/join` works even if you have not linked a Spotify account — the bot joins in lightweight SoundCloud-only mode (isolated PulseAudio sink + Opus pipeline, no Chrome process or Spotify OAuth token required).
- **Unified SQLite queue & Spotify handoff**: Active sessions and the per-server FIFO playback queue are persisted in `/data/musicbot.db`. Queued SoundCloud tracks automatically pause Spotify and mute Chrome's PulseAudio input during playback, then cleanly resume Spotify once the queue finishes. Supports play-next insertion (`play_next:true`), `/move`, `/remove`, `/shuffle`, and `/clear`.
- **Restart & update position resume**: Active voice channels, host users, volume, queue state, and live playback positions for **both** Spotify (`context_uri`, `track_uri`, `position_ms`) and SoundCloud tracks are saved to SQLite. After a container restart or update, the bot automatically rejoins occupied voice channels and resumes right where playback left off.
- **Audio quality & jitter resilience**:
  - End-to-end `48 kHz` stereo `float32le` PulseAudio (`soxr-hq` resampling) into `libopus` (fullband, complexity 10, music signal tuning).
  - **1-second audio prebuffer** (`50 × 20 ms` frames) with phase-locked RTP pacing to absorb network/decode jitter.
  - **Automatic Discord voice channel bitrate syncing** (dynamically tracks the channel's bitrate limit and updates on channel edits) plus `/quality` live bitrate switching mid-song (`64–510 kbps`).
  - **Constrained VBR (CVBR)** and **Opus In-Band FEC** for resilient packet-loss recovery.
  - **Linux kernel BPF voice UDP filter** (`SO_ATTACH_FILTER`) that passes Discord IP discovery packets while discarding unneeded incoming voice RTP/RTCP traffic in the kernel, paired with `512 KiB` socket buffers and DSCP EF QoS marking.
  - Automatic silence gating and per-song playback telemetry via `/benchmarks`.
- **Simultaneous multi-server playback**: Each server gets its own isolated PulseAudio null sink and playback session — Server A and Server B can stream independently at the same time.
- **Access control & auto-leave**:
  - Optional `GUILD_IDS` (or `GUILD_ID`) for guild allowlisting + instant guild slash command registration, or leave empty for global commands.
  - Optional `ALLOWED_USER_IDS` / `ALLOWED_ROLE_IDS` ACLs.
  - Auto-leaves a server's voice channel and tears down its session cleanly after a 30-second grace period if everyone else leaves, or after `IDLE_LEAVE_TIMEOUT` (default `2m`; set `0` to disable) when no music is playing (including while paused).

## Setup

### 1. Create the Discord Bot

1. Open the [Discord Developer Portal](https://discord.com/developers/applications) and create an application.
2. Under **Bot**, copy the **Token** (leave privileged gateway intents **OFF** — the bot only uses `Guilds` and `GuildVoiceStates`).
3. Under **OAuth2 → URL Generator**, select scopes `bot` and `applications.commands`, and grant permissions `Connect`, `Speak`, and `View Channels`. Alternatively, start the container first and click the `invite_url` printed in `docker compose logs` (or run `/invite` inside an existing server).

### 2. Create a Spotify Developer App

1. Open the [Spotify Developer Dashboard](https://developer.spotify.com/dashboard) (the app owner must have Spotify Premium) and create an app.
2. Under **Settings → Redirect URIs**, add your callback URI:
   - Local loopback: `http://127.0.0.1:8080/callback` (Spotify bans `http://localhost`; use `127.0.0.1`, `[::1]`, or an `https://` URL).
   - Remote HTTPS reverse proxy (optional): `https://your-domain.example/callback`.
3. Under **User Management**, add up to **5 Spotify Premium accounts** allowed to link (Spotify Development Mode cap).
4. Copy the **Client ID** and **Client Secret**.

> Note: Individual Discord users do **not** need to run `/link` if they only want SoundCloud playback (including YouTube links and search queries auto-matched to SoundCloud) — `/join` automatically starts in SoundCloud-only mode when no Spotify account is linked.

### 3. Configure `.env`

Copy `.env.example` to `.env`:

```bash
cp .env.example .env
```

Set `DISCORD_TOKEN`, `SPOTIFY_CLIENT_ID`, `SPOTIFY_CLIENT_SECRET`, and `SPOTIFY_REDIRECT_URI`, plus optional `GUILD_IDS` / `ALLOWED_USER_IDS` / `ALLOWED_ROLE_IDS`.

### 4. Build and Run with Docker (`linux/amd64` & `linux/arm64`)

Build locally with Docker Compose:

```bash
docker compose up -d --build
```

#### Prebuilt Images & CI/CD (GHCR)

GitHub Actions (`.github/workflows/ci-cd.yml`) runs `go vet ./...` and `go test -race -count=1 ./...` on pushes and pull requests to `main`, and automatically builds and publishes multi-arch (`linux/amd64`, `linux/arm64`) container images to GitHub Container Registry:

```bash
docker pull ghcr.io/netxer/musicbot:latest
```

Images are published with `latest`, `main`, semver (`v*`), and `sha-*` tags.

### 5. Join a Voice Channel and Play

- **SoundCloud & YouTube Auto-Matching (no Spotify link required)**:
  1. Join a voice channel and run **`/join`**.
  2. Queue songs, playlists, or search queries with **`/que <song>`** (e.g., a SoundCloud track/set, a YouTube link/playlist auto-matched to SoundCloud, or search terms).
- **Spotify Connect (optional — enables Spotify links + Spotify priority matching)**:
  1. In Discord, run **`/link`** — the bot sends a private (ephemeral) Spotify authorization link visible only to you.
  2. Open the link and approve with your Spotify Premium account.
     - If you are running on the same host with `http://127.0.0.1:8080/callback`, linking completes automatically in the browser.
     - If you open the link from another device on `127.0.0.1`, copy the redirected URL (`http://127.0.0.1:8080/callback?code=...&state=...`) from the browser's address bar and run **`/link callback_url:<url>`**.
  3. Join a voice channel and run **`/join`**, then pick **Discord Music Bot** (or your `SPOTIFY_DEVICE_NAME`) in Spotify's **Devices Available**, or queue Spotify links, YouTube links (auto-matched to Spotify first, SoundCloud fallback), SoundCloud links, or search queries via **`/que`**.

## Slash Commands

`/status` acts as the bot's live **Main Menu** (also attached automatically on `/join` and `/rejoin`), showing Now Playing, an Up Next preview, and interactive controls (Previous, Pause/Resume, Next, Refresh, Vol −, Vol +, Shuffle, and Leave) that automatically update whenever songs are queued via `/que` or playback changes.

| Command | Description |
|---|---|
| `/link [callback_url]` | Generate a private Spotify OAuth link (or finish linking with a pasted `callback_url`) |
| `/unlink` | Disconnect and delete your saved Spotify credentials |
| `/join [force]` | Join your voice channel (uses your linked Spotify account if connected, or starts in SoundCloud-only mode; `force:true` switches host or moves your stream from another server) |
| `/rejoin` | Rejoin your voice channel and resume the last song played before the bot left (remembered in SQLite for 24 hours, then automatically deleted) |
| `/leave` | Leave this server's voice channel and tear down the active playback session |
| `/que <song> [play_next]` | Add a Spotify link/URI, SoundCloud track/set, YouTube link/playlist (auto-matched to Spotify first, SoundCloud fallback), or search query (playlists expanded up to 50 tracks); set `play_next:true` to insert at the front |
| `/queue` | View the currently playing song and upcoming queue (with interactive control buttons) |
| `/history [query] [limit]` | Show recently played songs in this server (with optional search filter) |
| `/remove <position>` | Remove a song from the queue by its 1-based position number from `/queue` |
| `/move <from> <to>` | Reorder a queued song from one 1-based position to another |
| `/shuffle` | Randomly shuffle all upcoming songs in this server's queue |
| `/clear` | Clear all upcoming songs from this server's queue |
| `/pause` | Pause the currently playing Spotify or SoundCloud track |
| `/resume` | Resume a paused Spotify or SoundCloud track |
| `/seek <position>` | Seek within the current track (e.g., `1:30` or seconds) |
| `/next` | Skip to the next song in the queue (or next Spotify track) |
| `/previous` | Go back to the previous song |
| `/volume <percent>` | Set playback volume (`0–100`) for this server (applies live to both Spotify and SoundCloud) |
| `/quality [level]` | View or switch the Opus encoder bitrate preset live mid-song (`max` 510 kbps, `ultra` 384 kbps, `very_high` 256 kbps, `high` 128 kbps, `standard` 96 kbps, `low` 64 kbps) |
| `/status` | Show this server's active voice/playback status, audio quality, and your personal Spotify link status (with interactive control buttons) |
| `/benchmarks [count]` | Show recent per-song playback duration, drift, jitter/send gaps, underruns, and CPU benchmarks (`1–10`, default `5`) |
| `/invite [public]` | Show an invite card and **Add Bot to Server** button to add the bot to another server (set `public:true` to share in channel). When `GUILD_IDS` is unset, an **Invite Bot** button also appears on the `/status` Main Menu and on the web landing page (`/` and `/invite`) |
