# Discord Spotify Connect Music Bot (Go)

A Go Discord bot that exposes itself as a native **Spotify Connect** device (`go-librespot`) and streams real-time **Opus** audio with Discord **DAVE** end-to-end voice encryption (`disgo` + `dave-go`).

## Features

- Appears directly in Spotify's device picker (**Devices Available**) from anywhere via Spotify OAuth Device Authorization (`spotify.com/pair`) — no LAN/Zeroconf required.
- Single Go binary inside Docker (`go-librespot` + `disgo` + `dave-go` + `libopus`) with persistent `/data/state.json` credentials and audio cache.
- 44.1 kHz → 48 kHz Catmull-Rom resampling and real-time 20ms Opus framing over a low-latency POSIX FIFO.
- Single-session lock across servers:
  - **Private / specific servers**: set `GUILD_IDS` (or `GUILD_ID`) for instant guild command registration and strict server allowlisting.
  - **Multi-server sharing**: leave `GUILD_IDS` empty for global commands (or list multiple IDs). `/join` refuses to interrupt an active voice session in another server unless `/join force:true` is used by an authorized user/admin.
  - Optional `ALLOWED_USER_IDS` / `ALLOWED_ROLE_IDS` ACLs.
- Auto-leaves the voice channel and pauses Spotify playback when everyone else leaves.

## Setup

### 1. Create the Discord Bot

1. Open the [Discord Developer Portal](https://discord.com/developers/applications) and create an application.
2. Under **Bot**, copy the **Token** (no privileged gateway intents are needed; the bot only uses `Guilds` and `GuildVoiceStates`).
3. Under **OAuth2 → URL Generator**, select scopes `bot` and `applications.commands`, and grant permissions `Connect` and `Speak` (plus `View Channels`). Alternatively, start the container first and click the `invite_url` printed in `docker compose logs` (or run `/invite` inside an existing server).

### 2. Configure `.env`

Copy `.env.example` to `.env`:

```bash
cp .env.example .env
```

Set `DISCORD_TOKEN`, and configure `GUILD_IDS` / `ALLOWED_USER_IDS` / `ALLOWED_ROLE_IDS` as desired.

### 3. Build and Run with Docker

```bash
docker compose up -d --build
```

### 4. Link Your Spotify Account (First Run)

View the container logs (or run `/status` in Discord):

```bash
docker compose logs -f
```

Open the printed `https://accounts.spotify.com/pair` (or `spotify.com/pair`) link, enter the displayed pairing code, and approve with your Spotify Premium account. Credentials are saved to the `musicbot_data` Docker volume (`/data/state.json`), so subsequent restarts stay signed in automatically.

## Slash Commands

| Command | Description |
|---|---|
| `/join [force]` | Join your voice channel and stream Spotify Connect audio (`force:true` moves the bot from another server if permitted) |
| `/leave` | Leave the voice channel and pause Spotify playback |
| `/volume <percent>` | Set Spotify playback volume (`0–100`) |
| `/status` | Show Spotify pairing prompt (if unauthenticated) or current device, track, volume, and voice state |
| `/invite` | Show the Discord OAuth2 link to add the bot to another server |
