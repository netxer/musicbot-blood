# Live smoke test

Manual, credential-dependent verification of the Docker image. The
`blood check` / `blood test` gate does not cover live Discord, Spotify,
YouTube, or SoundCloud behaviour.

## Prerequisites

- Docker with Compose.
- Credentials (never commit them):
  - `DISCORD_TOKEN` — Discord Developer Portal bot token.
  - `SPOTIFY_CLIENT_ID`, `SPOTIFY_CLIENT_SECRET`,
    `SPOTIFY_REDIRECT_URI` — Spotify Developer app. The app owner needs
    Spotify Premium for `/link` / Spotify Connect.
- A Discord server and a voice channel you can join.
- Create `.env` from the template and fill in real values:

```bash
cp .env.example .env
```

## 1. Build

```bash
docker build -t musicbot .
```

Expect: both stages complete and `musicbot` is tagged locally.
(Equivalent: `docker compose build`.)

## 2. Startup without credentials (no `.env` needed)

```bash
docker run --rm musicbot
```

Expect: entrypoint prints `Widevine CDM verified`, starts Xvfb and
PulseAudio, then the bot exits with a config error for the missing
`DISCORD_TOKEN`. It must not hang or panic. Capture the log (Bash):

```bash
set -o pipefail
docker run --rm musicbot 2>&1 | tee smoke-no-token.log
echo "exit=$?"
```

Expect exit status `1` from the container (missing token), not a
pipeline success from `tee`.

## 3. Start with credentials

```bash
docker compose up -d
docker compose logs -f musicbot
```

Expect: bot connects to Discord, slash commands register, no crash loop.
Leave the log capture running; paste the relevant section into the
report for each failure below. Detach from the log stream with
`Ctrl+C` — do not run `docker compose down` yet, or the bot stops
before the Discord checks. Stop the container only after section 4:

```bash
docker compose down
```

## 4. Discord checks (in a voice channel)

Record pass/fail for each, with the log lines around it.

1. `/join` — without linking Spotify first, the bot should join in
   SoundCloud-only mode.
2. `/que <Spotify track URL>` — requires `/link` first (Premium):
   run `/link`, complete the OAuth flow, then `/join force:true`, then
   queue the track. Expect it to play in Discord.
3. `/que <SoundCloud track URL>` — expect it to queue and play.
4. `/que <YouTube video URL>` — expect it to queue and play
   (metadata cleaned and resolved; record what source it actually
   plays from).
5. `/next` — queue at least two tracks, wait until the first is
   playing, then run `/next`; expect playback to advance to the second
   queued item.
6. `/leave` — expect the bot to leave the voice channel and tear down
   the session.
7. (BLOCKED — restart / `/rejoin` resume) Do not expect automatic
   resume after `docker compose restart`, or a successful `/rejoin`:
   startup only calls `store_init()` and builds a fresh runtime
   (`blood/main.blood:17,27`), `bot_runtime_new` starts
   `last_playback` empty, and nothing populates or loads it from
   SQLite — `/rejoin` reads only that in-memory map and replies
   `REJOIN_NO_TRACK_MSG`. Re-check this step only after runtime
   restore is implemented.

## Reporting

For each check, record: pass/fail, what was observed, and the
`docker compose logs` excerpt. Any failure becomes its own fix commit
with the full gate (`blood check` + `blood test` + `blood build`)
and an audit before moving on.
