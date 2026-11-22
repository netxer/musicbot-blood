# Discord Spotify Connect Music Bot (Go)

A Go Discord bot where each Discord user links their own Spotify Premium account via `/link`, turning the bot into an on-demand **Spotify Connect** device powered by the official **Spotify Web Playback SDK** (headless `google-chrome-stable` with Widevine CDM on `Xvfb` + isolated per-session `PulseAudio` sinks) that streams real-time **Opus** audio with Discord **DAVE** end-to-end voice encryption (`disgo` + `dave-go`).

## Features

- **Per-user Spotify OAuth2 (`/link` & `/unlink`)**: Each user gets a private OAuth2 authorization link to connect their personal Spotify Premium account; tokens are stored per user under `/data/users/<discord_user_id>/oauth.json` and automatically refreshed.
- **Official Web Playback SDK + Widevine DRM**: Uses Google Chrome's bundled Widevine CDM rather than legacy `go-librespot` eSDK v1 raw AES keys, so newly created and non-grandfathered Spotify Premium accounts work normally.
- **On-demand isolated sessions**: Each server's `/join` spawns an isolated PulseAudio null sink (`48 kHz` stereo `float32le`) + Chrome player session and tears down Chrome and the PulseAudio sink cleanly on `/leave` or auto-leave.
- **Restart & update resume (SQLite)**: Active voice channels, host users, volume, and live Spotify playback state (`context_uri`, `track_uri`, `position_ms`) are persisted to `/data/musicbot.db`. After a container restart or update, the bot automatically rejoins occupied voice channels and resumes playback where it left off.
- **Simultaneous multi-server playback**: Server A can stream User A's Spotify while Server B independently streams User B's Spotify at the same time.
- **Silence gating & Opus framing**: `parec` feeds `48 kHz` PCM directly into `libopus` with automatic silence gating so Discord's speaking indicator turns off when playback pauses or stops.
- **Access control & auto-leave**:
  - Optional `GUILD_IDS` (or `GUILD_ID`) for guild allowlisting + instant guild command registration, or leave empty for global commands.
  - Optional `ALLOWED_USER_IDS` / `ALLOWED_ROLE_IDS` ACLs.
  - Auto-leaves each server's voice channel and closes that server's Spotify session after a 30-second grace period if everyone else leaves.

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

### 3. Configure `.env`

Copy `.env.example` to `.env`:

```bash
cp .env.example .env
```

Set `DISCORD_TOKEN`, `SPOTIFY_CLIENT_ID`, `SPOTIFY_CLIENT_SECRET`, and `SPOTIFY_REDIRECT_URI`, plus optional `GUILD_IDS` / `ALLOWED_USER_IDS` / `ALLOWED_ROLE_IDS`.

### 4. Build and Run with Docker (`linux/amd64`)

```bash
docker compose up -d --build
```

### 5. Link Your Spotify Account and Play

1. In Discord, run **`/link`** — the bot sends a private (ephemeral) Spotify authorization link visible only to you.
2. Open the link and approve with your Spotify Premium account.
   - If you are running on the same host with `http://127.0.0.1:8080/callback`, linking completes automatically in the browser.
   - If you open the link from another device on `127.0.0.1`, copy the redirected URL (`http://127.0.0.1:8080/callback?code=...&state=...`) from the browser's address bar and run **`/link callback_url:<url>`**.
3. Join a voice channel and run **`/join`**, then pick **Discord Music Bot** (or your `SPOTIFY_DEVICE_NAME`) in Spotify's **Devices Available**.

## Slash Commands

| Command | Description |
|---|---|
| `/link [callback_url]` | Generate a private Spotify OAuth link (or finish linking with a pasted `callback_url`) |
| `/unlink` | Disconnect and delete your saved Spotify credentials |
| `/join [force]` | Join your voice channel using your linked Spotify account (`force:true` switches host or moves your stream from another server) |
| `/leave` | Leave this server's voice channel and disconnect Spotify |
| `/que <song>` | Add a Spotify track or episode link/URI to the playback queue (starts playing immediately if idle) |
| `/next` | Skip to the next song |
| `/previous` | Go back to the previous song |
| `/volume <percent>` | Set Spotify playback volume (`0–100`) for this server |
| `/status` | Show this server's active voice/Spotify playback status and your personal link status |
| `/invite` | Show the Discord OAuth2 link to add the bot to another server |
