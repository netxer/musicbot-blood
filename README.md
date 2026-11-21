# Discord Spotify Connect Music Bot (Go)

A Go Discord bot where each Discord user links their own Spotify Premium account via `/link`, turning the bot into an on-demand **Spotify Connect** device (`go-librespot`) that streams real-time **Opus** audio with Discord **DAVE** end-to-end voice encryption (`disgo` + `dave-go`).

## Features

- **Per-user Spotify Connect (`/link` & `/unlink`)**: Each user gets an ephemeral private `spotify.com/pair` link to connect their personal Spotify Premium account; credentials are stored per user under `/data/users/<discord_user_id>/state.json`.
- **On-demand Spotify Connect sessions**: Your Spotify device comes online when you run `/join` and disconnects cleanly on `/leave` or auto-leave.
- **Simultaneous multi-server playback**: Server A can stream User A's Spotify while Server B independently streams User B's Spotify at the same time.
- **Audio pipeline**: 44.1 kHz → 48 kHz Catmull-Rom resampling and real-time 20ms Opus framing over per-session POSIX FIFOs.
- **Access control & auto-leave**:
  - Optional `GUILD_IDS` (or `GUILD_ID`) for guild allowlisting + instant guild command registration, or leave empty for global commands.
  - Optional `ALLOWED_USER_IDS` / `ALLOWED_ROLE_IDS` ACLs.
  - Auto-leaves each server's voice channel and closes that server's Spotify session when everyone else leaves.

## Setup

### 1. Create the Discord Bot

1. Open the [Discord Developer Portal](https://discord.com/developers/applications) and create an application.
2. Under **Bot**, copy the **Token** (leave privileged gateway intents **OFF** — the bot only uses `Guilds` and `GuildVoiceStates`).
3. Under **OAuth2 → URL Generator**, select scopes `bot` and `applications.commands`, and grant permissions `Connect`, `Speak`, and `View Channels`. Alternatively, start the container first and click the `invite_url` printed in `docker compose logs` (or run `/invite` inside an existing server).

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

### 4. Link Your Spotify Account and Play

1. In Discord, run **`/link`** — the bot sends a private (ephemeral) `spotify.com/pair` link and code visible only to you.
2. Open the link and approve with your Spotify Premium account. The `/link` message updates once linked.
3. Join a voice channel and run **`/join`**, then pick **Discord Music Bot** (or your `SPOTIFY_DEVICE_NAME`) in Spotify's **Devices Available**.

## Slash Commands

| Command | Description |
|---|---|
| `/link` | Generate a private `spotify.com/pair` link to connect your personal Spotify account |
| `/unlink` | Disconnect and delete your saved Spotify credentials |
| `/join [force]` | Join your voice channel using your linked Spotify account (`force:true` switches host or moves your stream from another server) |
| `/leave` | Leave this server's voice channel and disconnect Spotify |
| `/volume <percent>` | Set Spotify playback volume (`0–100`) for this server |
| `/status` | Show this server's active voice/Spotify playback status and your personal link status |
| `/invite` | Show the Discord OAuth2 link to add the bot to another server |
