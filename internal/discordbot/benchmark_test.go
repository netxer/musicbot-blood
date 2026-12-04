package discordbot

import (
	"context"
	"log/slog"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"musicbot/internal/audio"
	"musicbot/internal/metrics"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

type fakeAudioStats struct {
	mu    sync.Mutex
	stats audio.Stats
}

func (f *fakeAudioStats) AudioStats() audio.Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}

func (f *fakeAudioStats) ResetAudioIntervalStats() {
	f.mu.Lock()
	f.stats.MaxReadGapMs = 0
	f.stats.MinQueueLen = 0
	f.stats.MaxQueueLen = 0
	f.stats.HasQueueStats = false
	f.mu.Unlock()
}

func (f *fakeAudioStats) set(st audio.Stats) {
	f.mu.Lock()
	f.stats = st
	f.mu.Unlock()
}

type fakeSenderStats struct {
	mu    sync.Mutex
	stats senderStats
}

func (f *fakeSenderStats) Stats() senderStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}

func (f *fakeSenderStats) ResetIntervalStats() {
	f.mu.Lock()
	f.stats.MinSendGapMs = 0
	f.stats.MaxSendGapMs = 0
	f.mu.Unlock()
}

func (f *fakeSenderStats) set(st senderStats) {
	f.mu.Lock()
	f.stats = st
	f.mu.Unlock()
}

func newTrackStatus(uri, name string, artists []string, durationMs int, posMs int64, paused, buffering, stopped bool) *spotify.Status {
	if stopped {
		return &spotify.Status{Connected: true, Stopped: true}
	}
	return &spotify.Status{
		Connected: true,
		Paused:    paused,
		Buffering: buffering,
		Track: &spotify.TrackInfo{
			URI:        uri,
			Name:       name,
			Artists:    artists,
			DurationMs: durationMs,
			PositionMs: posMs,
		},
	}
}

func TestSongBenchmarkTracker_CompletedTrackAndSQLitePersistence(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bench_complete.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Unix(1760000000, 0).UTC()
	audioStats := &fakeAudioStats{}
	sndStats := &fakeSenderStats{}

	cpuIdx := 0
	cpuSamples := []metrics.CPUSample{
		{UsageUsec: 900_000, ThrottledUsec: 0, SampledAt: now.Add(-1 * time.Second)},
		{UsageUsec: 1_000_000, ThrottledUsec: 0, SampledAt: now},
		{UsageUsec: 1_100_000, ThrottledUsec: 0, SampledAt: now.Add(1 * time.Second)}, // 10%
	}
	cpuFn := func() (metrics.CPUSample, bool) {
		if cpuIdx >= len(cpuSamples) {
			return cpuSamples[len(cpuSamples)-1], true
		}
		s := cpuSamples[cpuIdx]
		cpuIdx++
		return s, true
	}

	tracker := newSongBenchmarkTrackerWithDeps(
		"guild-1",
		slog.New(slog.DiscardHandler),
		st,
		audioStats,
		func() senderStatsSource { return sndStats },
		func() time.Time { return now },
		cpuFn,
		0,
	)

	// Start track 1 (180s).
	audioStats.set(audio.Stats{FramesEncoded: 100, FramesDropped: 0, Underruns: 0, MinQueueLen: 12, MaxQueueLen: 16, HasQueueStats: true, MaxReadGapMs: 22})
	sndStats.set(senderStats{FramesSent: 100, MinSendGapMs: 19, MaxSendGapMs: 21})
	tracker.OnState(newTrackStatus("spotify:track:1", "Track One", []string{"Artist A"}, 180000, 0, false, false, false))

	// Sample CPU after 1s.
	tracker.sampleCPUOnce()

	// Advance position ticks cleanly at exact 1.0x speed.
	for _, sec := range []int64{60, 120, 177} {
		now = time.Unix(1760000000+sec, 0).UTC()
		tracker.OnPositionTick(spotify.PositionTick{
			TrackURI:   "spotify:track:1",
			PositionMs: sec * 1000,
			DurationMs: 180000,
		})
	}

	// Update final audio/sender counters and switch to track 2 at t=180s.
	now = time.Unix(1760000180, 0).UTC()
	audioStats.set(audio.Stats{FramesEncoded: 9100, FramesDropped: 0, Underruns: 0, MinQueueLen: 11, MaxQueueLen: 17, HasQueueStats: true, MaxReadGapMs: 25})
	sndStats.set(senderStats{FramesSent: 9098, MinSendGapMs: 18, MaxSendGapMs: 23})
	tracker.OnState(newTrackStatus("spotify:track:2", "Track Two", []string{"Artist B"}, 200000, 0, false, false, false))

	tracker.Close("shutdown")

	rows, err := st.ListSongBenchmarks(context.Background(), "guild-1", 10)
	if err != nil {
		t.Fatalf("ListSongBenchmarks: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	b := rows[0]
	if b.TrackURI != "spotify:track:1" || b.EndReason != "completed" || b.Anomaly != "" {
		t.Fatalf("unexpected completed benchmark row: %+v", b)
	}
	if b.ExpectedDurationMs != 180000 || b.PlayedSpotifyMs != 180000 || b.ActualWallMs != 180000 || b.DriftMs != 0 {
		t.Fatalf("duration mismatch: %+v", b)
	}
	if math.Abs(b.SpeedRatio-1.0) > 0.001 {
		t.Fatalf("SpeedRatio = %v, want 1.0", b.SpeedRatio)
	}
	if b.FramesEncoded != 9000 || b.FramesSent != 8998 || b.MinSendGapMs != 18 || b.MaxSendGapMs != 23 || b.MaxReadGapMs != 25 {
		t.Fatalf("pipeline/sender telemetry mismatch: %+v", b)
	}
	if math.Abs(b.AvgCPUPct-10.0) > 0.1 || math.Abs(b.PeakCPUPct-10.0) > 0.1 {
		t.Fatalf("CPU mismatch: avg=%v peak=%v", b.AvgCPUPct, b.PeakCPUPct)
	}
}

func TestSongBenchmarkTracker_PauseExcludedFromDrift(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bench_pause.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Unix(1760001000, 0).UTC()
	tracker := newSongBenchmarkTrackerWithDeps(
		"guild-pause",
		slog.New(slog.DiscardHandler),
		st,
		nil,
		nil,
		func() time.Time { return now },
		nil,
		0,
	)

	// Play 0..30s
	tracker.OnState(newTrackStatus("spotify:track:p", "Paused Track", []string{"A"}, 60000, 0, false, false, false))
	now = now.Add(30 * time.Second)
	tracker.OnState(newTrackStatus("spotify:track:p", "Paused Track", []string{"A"}, 60000, 30000, true, false, false))

	// Stay paused for 2 minutes
	now = now.Add(120 * time.Second)
	tracker.OnState(newTrackStatus("spotify:track:p", "Paused Track", []string{"A"}, 60000, 30000, false, false, false))

	// Play remaining 30s and complete cleanly
	now = now.Add(30 * time.Second)
	tracker.OnState(newTrackStatus("", "", nil, 0, 0, false, false, true))
	tracker.Close("done")

	rows, err := st.ListSongBenchmarks(context.Background(), "guild-pause", 5)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	b := rows[0]
	if b.ActualWallMs != 60000 || b.PlayedSpotifyMs != 60000 || b.DriftMs != 0 || b.PauseCount != 1 || b.EndReason != "completed" || b.Anomaly != "" {
		t.Fatalf("pause handling mismatch: %+v", b)
	}
}

func TestSongBenchmarkTracker_SeekExcludedFromDrift(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bench_seek.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Unix(1760002000, 0).UTC()
	tracker := newSongBenchmarkTrackerWithDeps(
		"guild-seek",
		slog.New(slog.DiscardHandler),
		st,
		nil,
		nil,
		func() time.Time { return now },
		nil,
		0,
	)

	// Start 120s song at pos 0, play 10s
	tracker.OnState(newTrackStatus("spotify:track:s", "Seek Song", []string{"B"}, 120000, 0, false, false, false))
	now = now.Add(10 * time.Second)
	tracker.OnPositionTick(spotify.PositionTick{TrackURI: "spotify:track:s", PositionMs: 10000, DurationMs: 120000})

	// Seek forward to 70,000ms within 500ms wall time
	now = now.Add(500 * time.Millisecond)
	tracker.OnState(newTrackStatus("spotify:track:s", "Seek Song", []string{"B"}, 120000, 70000, false, false, false))

	// Play remaining 50s to completion
	now = now.Add(50 * time.Second)
	tracker.OnState(newTrackStatus("spotify:track:next", "Next", []string{"C"}, 120000, 0, false, false, false))
	tracker.Close("done")

	rows, err := st.ListSongBenchmarks(context.Background(), "guild-seek", 5)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	b := rows[0]
	if b.SeekCount != 1 || b.PlayedSpotifyMs != 60000 || b.ActualWallMs != 60000 || b.DriftMs != 0 || b.EndReason != "completed" || b.Anomaly != "" {
		t.Fatalf("seek handling mismatch: %+v", b)
	}
}

func TestSongBenchmarkTracker_AnomalyDetectionDriftUnderrunAndCPUSpike(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bench_anom.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Unix(1760003000, 0).UTC()
	audioStats := &fakeAudioStats{}
	sndStats := &fakeSenderStats{}

	cpuIdx := 0
	cpuSamples := []metrics.CPUSample{
		{UsageUsec: 9_900_000, ThrottledUsec: 0, SampledAt: now.Add(-1 * time.Second)},
		{UsageUsec: 10_000_000, ThrottledUsec: 0, SampledAt: now},
		{UsageUsec: 10_920_000, ThrottledUsec: 25_000, SampledAt: now.Add(1 * time.Second)}, // 92% CPU, 25ms throttled
	}
	cpuFn := func() (metrics.CPUSample, bool) {
		if cpuIdx >= len(cpuSamples) {
			return cpuSamples[len(cpuSamples)-1], true
		}
		s := cpuSamples[cpuIdx]
		cpuIdx++
		return s, true
	}

	tracker := newSongBenchmarkTrackerWithDeps(
		"guild-anom",
		slog.New(slog.DiscardHandler),
		st,
		audioStats,
		func() senderStatsSource { return sndStats },
		func() time.Time { return now },
		cpuFn,
		0,
	)

	tracker.OnState(newTrackStatus("spotify:track:slow", "Slow Song", []string{"Artist"}, 60000, 0, false, false, false))
	tracker.sampleCPUOnce()

	// Spotify progressed 58,000ms while 64,000ms of wall time elapsed (+6000ms slow drift).
	now = now.Add(62 * time.Second)
	tracker.OnPositionTick(spotify.PositionTick{TrackURI: "spotify:track:slow", PositionMs: 58000, DurationMs: 60000})

	now = now.Add(2 * time.Second)
	audioStats.set(audio.Stats{FramesEncoded: 3195, FramesDropped: 4, Underruns: 2, MinQueueLen: 0, MaxQueueLen: 40, HasQueueStats: true, MaxReadGapMs: 320})
	sndStats.set(senderStats{FramesSent: 3090, UnderrunSkips: 2, MinSendGapMs: 8, MaxSendGapMs: 110})

	tracker.OnState(newTrackStatus("spotify:track:2", "Next", []string{"A"}, 60000, 0, false, false, false))
	tracker.Close("done")

	rows, err := st.ListSongBenchmarks(context.Background(), "guild-anom", 5)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	b := rows[0]
	wantAnomaly := "speed_drift,underruns,dropped,read_gap,send_burst,send_stall,cpu_spike,cpu_throttled"
	if b.Anomaly != wantAnomaly {
		t.Fatalf("Anomaly = %q, want %q", b.Anomaly, wantAnomaly)
	}
	if b.DriftMs != 4000 || b.EndReason != "completed" || b.CPUThrottledMs != 25 || b.Underruns != 2 || b.FramesDropped != 4 {
		t.Fatalf("unexpected anomaly benchmark values: %+v", b)
	}
}

func TestSongBenchmarkTracker_MidSongSkipWithPositionTicks(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bench_skip.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Unix(1760004000, 0).UTC()
	tracker := newSongBenchmarkTrackerWithDeps(
		"guild-skip",
		slog.New(slog.DiscardHandler),
		st,
		nil,
		nil,
		func() time.Time { return now },
		nil,
		0,
	)

	tracker.OnState(newTrackStatus("spotify:track:sk", "Skipped Song", []string{"D"}, 240000, 0, false, false, false))
	for _, sec := range []int64{10, 20, 30} {
		now = time.Unix(1760004000+sec, 0).UTC()
		tracker.OnPositionTick(spotify.PositionTick{TrackURI: "spotify:track:sk", PositionMs: sec * 1000, DurationMs: 240000})
	}

	// Skipped at 42s into a 240s track.
	now = now.Add(12 * time.Second)
	tracker.OnState(newTrackStatus("spotify:track:next", "Next Track", []string{"E"}, 180000, 0, false, false, false))
	tracker.Close("done")

	rows, err := st.ListSongBenchmarks(context.Background(), "guild-skip", 5)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	b := rows[0]
	if b.EndReason != "skipped" || b.PlayedSpotifyMs != 42000 || b.ActualWallMs != 42000 || b.DriftMs != 0 {
		t.Fatalf("mid-song skip mismatch: %+v", b)
	}
}

func TestClassifyBenchmarkAnomaly_AudioGap(t *testing.T) {
	hypno := state.SongBenchmark{
		ActualWallMs:    187910,
		PlayedSpotifyMs: 187843,
		FramesEncoded:   9307,
		FramesSent:      9322,
		MinSendGapMs:    18,
		MaxSendGapMs:    21,
		MaxReadGapMs:    25,
		PeakCPUPct:      29.4,
		PauseCount:      0,
	}
	if got := classifyBenchmarkAnomaly(hypno); got != "audio_gap" {
		t.Fatalf("classifyBenchmarkAnomaly(Hypnodancer) = %q, want %q", got, "audio_gap")
	}

	normal := hypno
	normal.FramesEncoded = 9385
	if got := classifyBenchmarkAnomaly(normal); got != "" {
		t.Fatalf("classifyBenchmarkAnomaly(normal) = %q, want empty", got)
	}

	// Pauses may also leave unencoded gaps; PauseCount > 0 must not false-flag audio_gap.
	paused := hypno
	paused.PauseCount = 1
	if got := classifyBenchmarkAnomaly(paused); got != "" {
		t.Fatalf("classifyBenchmarkAnomaly(paused) = %q, want empty", got)
	}
}

func TestSongBenchmarkTracker_ExternalTrackLifecycleAndSpotifyIsolation(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bench_ext.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Unix(1760050000, 0).UTC()
	audioStats := &fakeAudioStats{}
	sndStats := &fakeSenderStats{}

	tracker := newSongBenchmarkTrackerWithDeps(
		"guild-ext",
		slog.New(slog.DiscardHandler),
		st,
		audioStats,
		func() senderStatsSource { return sndStats },
		func() time.Time { return now },
		nil,
		0,
	)

	audioStats.set(audio.Stats{FramesEncoded: 50, MinQueueLen: 45, MaxQueueLen: 50, HasQueueStats: true, MaxReadGapMs: 22})
	sndStats.set(senderStats{FramesSent: 50, MinSendGapMs: 19, MaxSendGapMs: 21})

	item := state.QueueItem{
		GuildID:    "guild-ext",
		Source:     "soundcloud",
		URL:        "https://soundcloud.com/dj/ext123",
		Title:      "SC LoFi Stream",
		Artist:     "", // should fall back to "SoundCloud"
		DurationMs: 90000,
	}
	tracker.OnExternalStart(item, 0, false)

	// Stray Spotify state/ticks while SoundCloud is playing must NOT clobber or finalize the external benchmark!
	now = now.Add(5 * time.Second)
	tracker.OnState(newTrackStatus("", "", nil, 0, 0, false, false, true))
	tracker.OnPositionTick(spotify.PositionTick{TrackURI: "spotify:track:stray", PositionMs: 1000, DurationMs: 180000})

	// Progress to 30s, pause for 60s, resume, seek to 60s, play 30s, drain 1s, end!
	now = now.Add(25 * time.Second)
	tracker.OnExternalProgress(item.URL, 30000)
	tracker.OnExternalPause(item.URL, 30000)

	now = now.Add(60 * time.Second)
	tracker.OnExternalResume(item.URL, 30000)

	now = now.Add(10 * time.Second)
	tracker.OnExternalSeek(item.URL, 40000, 60000, true)

	now = now.Add(30 * time.Second)
	tracker.OnExternalDraining(item.URL, 90000)

	// 1.05s tail drain should not add wall drift!
	now = now.Add(1050 * time.Millisecond)
	audioStats.set(audio.Stats{FramesEncoded: 3550, MinQueueLen: 44, MaxQueueLen: 50, HasQueueStats: true, MaxReadGapMs: 24})
	sndStats.set(senderStats{FramesSent: 3550, MinSendGapMs: 18, MaxSendGapMs: 22})
	tracker.OnExternalEnd(item.URL, 90000, "completed")
	// Duplicate OnExternalEnd must be a no-op.
	tracker.OnExternalEnd(item.URL, 90000, "completed")
	tracker.Close("done")

	rows, err := st.ListSongBenchmarks(context.Background(), "guild-ext", 10)
	if err != nil {
		t.Fatalf("ListSongBenchmarks: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(rows), rows)
	}
	b := rows[0]
	if b.TrackURI != item.URL || b.TrackName != item.Title || b.Artists != "SoundCloud" {
		t.Fatalf("external benchmark metadata mismatch: %+v", b)
	}
	if b.ActualWallMs != 70000 || b.PlayedSpotifyMs != 70000 || b.DriftMs != 0 || b.PauseCount != 1 || b.SeekCount != 1 || b.EndReason != "completed" || b.Anomaly != "" {
		t.Fatalf("external benchmark timing mismatch: %+v", b)
	}
	if b.FramesEncoded != 3500 || b.FramesSent != 3500 {
		t.Fatalf("external benchmark frame counts mismatch: %+v", b)
	}
}

func TestSongBenchmarkTracker_ConcurrentEmitAndClose(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bench_race.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	for iter := 0; iter < 50; iter++ {
		var nowMu sync.Mutex
		now := time.Unix(1760000000+int64(iter*100), 0).UTC()
		tracker := newSongBenchmarkTrackerWithDeps(
			"guild-race",
			slog.New(slog.DiscardHandler),
			st,
			nil,
			nil,
			func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			},
			nil,
			0,
		)

		tracker.OnState(newTrackStatus("spotify:track:race1", "Race Track", []string{"Artist"}, 180000, 0, false, false, false))
		nowMu.Lock()
		now = now.Add(5 * time.Second)
		nowMu.Unlock()

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			tracker.OnState(newTrackStatus("", "", nil, 0, 0, false, false, true))
		}()
		go func() {
			defer wg.Done()
			<-start
			tracker.Close("left")
		}()
		close(start)
		wg.Wait()
	}
}
