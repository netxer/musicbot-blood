# Blood port — task list

Rule: **one task at a time.** One task = one commit, verified with
`blood test` + `blood check` (+ `blood lint`), then stop and report.
No task starts until the previous one is verified. Go code is not
deleted until its Blood replacement is verified.

Scope note: the Go bot is 27,737 lines in 69 files. The pure-logic
tasks below are portable. Discord gateway / DAVE, Opus FFI,
PulseAudio, and Chrome/Widevine have no Blood package equivalent
yet — they are listed last as blocked decisions, not silently dropped.

## Done

- [x] 1. Opus quality presets — `blood/quality.blood`
      (port of `internal/audio/quality.go`)
- [x] 2. PCM scaling + volume clamp — `blood/pcm.blood`
      (port of `internal/media/pcm.go`)

- [x] 3. Resampler — `blood/resampler.blood`
      (port of `internal/audio/resampler.go`)
- [x] 4. ffmpeg / yt-dlp arg builders + `calc_position_ms` — `blood/player_common.blood`
      (port of `internal/media/player_common.go`)
- [x] 5. Input classification + YouTube ID extraction / playlist detection — `blood/resolve.blood`
      (pure helpers from `internal/media/resolve.go` / `youtube_resolve.go`)
- [x] 6. YouTube metadata cleaning — `blood/youtube_clean.blood`
      (port of `internal/media/youtube_resolve.go` cleaning helpers)
- [x] 7. Config loading — `blood/config.blood`
      (port of `internal/config/config.go`)

- [x] 8. Spotify pure data + OAuth URL building — `blood/spotify.blood`
      (pure parts of `internal/spotify/{types, oauth, user_store}.go`)
- [x] 9. Queue / session state — `blood/sessions.blood`,
      `blood/state_types.blood`, `blood/queue_pure.blood`,
      `blood/history_pure.blood`, `blood/store.blood`
      (session registry, state data types, pure queue and play-history
      helpers, SQLite `Store` over `sql` + `sql.sqlite`)
- [x] 10. Discord gateway + DAVE voice — `blood/discord_adapter.blood`
      (thin adapter over Bloodcord `main` `a5bea8ee`; pure-Blood DAVE/MLS.
      Bloodcord does not expose low-level DAVE handshake hooks, raw UDP,
      `SetSpeaking`, or a custom AudioSender — those stay internal)
- [x] 11. Opus encoder + PulseAudio pipeline — `blood/opus_ffi.blood`,
      `blood/pulse_ffi.blood`, `blood/pulse_pure.blood`
      (pure frame/bitrate validation and Pulse buffering/underrun helpers.
      C FFI is documented but unlinked: this Windows host has no `opus.h`
      / PulseAudio headers)
- [x] Discord control pure helpers — `blood/controls_pure.blood`
      (seek parse, control button IDs, status/last-playback formatting)
- [x] Spotify Web API pure helpers — `blood/spotify_webapi_pure.blood`
      (track/episode URI parse, search ranking, API error mapping)
- [x] Spotify OAuth pure helpers — `blood/spotify_oauth_pure.blood`
      (token form bodies, Basic auth, token/profile JSON, error mapping)
- [x] OAuth web pure helpers — `blood/oauth_web_pure.blood`
      (device name, redirect path, counts, invite URL, uptime)
- [x] Spotify player API helpers — `blood/spotify_player_api.blood`
      (queue/seek/pause/play/search URLs, play payloads, status mapping)
- [x] Spotify oauth.json codec — `blood/spotify_token_store.blood`
      (pretty JSON, RFC3339 expiry, Go zero-time, link-status mapping)
- [x] Spotify metadata helpers — `blood/spotify_meta.blood`
      (track/episode/oEmbed/search URLs and JSON parsers)
- [x] yt-dlp metadata parsers — `blood/ytdlp_meta.blood`
      (track/playlist JSON, thumbnails, source detection, host-checked URLs)
- [x] yt-dlp stream format picking — `blood/ytdlp_stream.blood`
      (direct HTTP stream checks, best audio format, header key trim)
- [x] YouTube HTML/JSON parsers — `blood/youtube_html.blood`
      (oEmbed, watch player response, playlist data, chapters, multi-track)
- [x] Remaining resolve helpers — `blood/resolve.blood`
      (dedupe, first line, SoundCloud/YouTube search targets)
- [x] Discord queue/history display helpers — `blood/bot_pure.blood`
      (invite URL, queue-add messages, history embed text, bitrate/position clamps)
- [x] Access control, Pulse sink selection, clamp helpers — `blood/access_pure.blood`,
      `blood/pulse_pure.blood`, `blood/manager_pure.blood`
- [x] Idle timeout, volume, invite, Spotify control helpers — `blood/bot_pure.blood`
- [x] Song benchmark anomaly and seek helpers — `blood/benchmark_pure.blood`
- [x] Session snapshot builders and cgroup CPU helpers — `blood/bot_pure.blood`,
      `blood/metrics_pure.blood`
- [x] Status and queue description helpers — `blood/bot_pure.blood`
- [x] Slash command catalog — `blood/commands_pure.blood`
- [x] OAuth landing page data and stats helpers — `blood/oauth_web_pure.blood`
- [x] OAuth callback page and URL parse helpers — `blood/oauth_web_pure.blood`
- [x] Player page rendering and quality reply helpers — `blood/chrome_player.blood`,
      `blood/bot_pure.blood`
- [x] /benchmarks description formatting — `blood/bot_pure.blood`
- [x] Slash-command reply helpers — `blood/bot_pure.blood`
- [x] Queue coordinator playback reply helpers — `blood/bot_pure.blood`
- [x] Stream cache TTL and previous-restart helpers — `blood/stream_cache.blood`
- [x] Queue view and external status helpers — `blood/bot_pure.blood`
- [x] Enqueue item and search-query helpers — `blood/queue_enqueue.blood`
- [x] Session, pipeline, WebSDK, restore, and benchmark helpers — `blood/session_pure.blood`,
      `blood/control_buttons.blood`, `blood/pipeline_pure.blood`, `blood/websdk_pure.blood`,
      `blood/restore_pure.blood`, `blood/benchmark_progress.blood`
- [x] Queue-state, benchmark-finish, audio, and history-record helpers — `blood/queue_state.blood`,
      `blood/benchmark_finish.blood`, `blood/audio_pure.blood`, `blood/history_record.blood`
- [x] Join decision and status field helpers — `blood/join_decision.blood`,
      `blood/status_fields.blood`
- [x] Session, control, and link reply helpers — `blood/session_replies.blood`
- [x] Remaining reply, skip-snapshot, and Go `%q` helpers — `blood/remaining_replies.blood`,
      `blood/go_print.blood`
- [x] Discord bot runtime, token disk I/O, and process entry — `blood/bot_runtime.blood`,
      `blood/token_fs.blood`, `blood/main.blood`
- [x] Live Spotify OAuth HTTP, `/link` callback server, Pulse/Chrome session
      start, Web Playback SDK HTTP/WS, and pause/resume/seek/skip/volume —
      `blood/spotify_http.blood`, `blood/oauth_runtime.blood`,
      `blood/pulse_runtime.blood`, `blood/chrome_runtime.blood`,
      `blood/session_runtime.blood`, `blood/http_runtime.blood`

## Remaining

- [x] 12. Chrome / Widevine Web Playback SDK — concurrent WS accept
      (poller-based), Pulse PCM capture into Discord voice (parec pump
      + Opus FFI), and external media process I/O (`blood/media_player.blood`:
      pacat + direct ffmpeg + yt-dlp|ffmpeg pipe stage) are ported and
      wired: SoundCloud queues start a `MediaPipeline` on `/que`, the
      audio pump drives it, `/leave` sets the stop flag, and a natural
      EOF pops the played head. Live-unverified: no ffmpeg/yt-dlp/pacat
      on the Windows dev host.
- [x] 13. Remove Go, switch Dockerfile/CI to Blood build — Go sources
      (`cmd/`, `internal/`, `go.mod`, `go.sum`) removed; Dockerfile builder
      stage now installs Blood 0.0.26 and runs `blood build`, CI runs
      `blood check` + `blood test` (+ non-blocking lint). The Blood
      replacement is verified by `blood check`/`test`/`build`; live
      runtime behavior is still unverified on this Windows host.
      No permanent Go shims remain.

## Hardening (post-port)

- [x] 2. Live Docker verification — image builds locally and in CI;
      the no-token startup path is verified (Widevine ok, fails fast
      on `DISCORD_TOKEN`). Live Discord checks (`/join`, `/que`,
      `/next`, `/leave`) are blocked on credentials; see
      `SMOKE_TEST.md`.
- [x] 3. Live gain/position for external media playback —
      per-guild `MediaControl`: `/volume` applies during playback,
      position is published from the pump (`7622851`, `cef0097`).
- [x] 4. YouTube -> Spotify resolution in `/que` — oEmbed/watch
      metadata, cleaned, resolved via `player_search_track`,
      queue-only only when unresolvable (`8c9c78d`, `799abf0`).
