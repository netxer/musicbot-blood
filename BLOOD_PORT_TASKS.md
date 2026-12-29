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

## Next (only one active)

- [ ] 9. Queue / session state — `internal/state/store.go`, `internal/discordbot/{queue_controller, sessions}.go` (needs a storage decision: Blood `sql` package vs keeping SQLite in a Go shim)

## Queued (do not start early) — `internal/state/store.go`, `internal/discordbot/{queue_controller, sessions}.go` (needs a storage decision: Blood `sql` package vs keeping SQLite in a Go shim)

## Blocked — decision needed before any work

- [ ] 10. Discord gateway + DAVE voice encryption — `internal/discordbot/bot.go`, `audio_sender.go` (no Blood Discord/DAVE package)
- [ ] 11. Opus encoder + PulseAudio pipeline — `internal/audio/{opus,pipeline,fifo}_*.go`, `internal/spotify/{pulse,manager}.go` (FFI / Linux-only)
- [ ] 12. Chrome / Widevine Web Playback SDK — `internal/spotify/manager.go` WS player (headless Chrome + Xvfb)
- [ ] 13. Remove Go, switch Dockerfile/CI to Blood build (only after 2–12 are done or explicitly accepted as permanent Go shims)
