package discordbot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"musicbot/internal/audio"
	"musicbot/internal/media"
	"musicbot/internal/metrics"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

const (
	benchmarkPersistTimeout = 2 * time.Second
	benchmarkCPUSampleEvery = 1 * time.Second

	minPersistWallMs      int64   = 1500
	minCompletionWallMs   int64   = 3000
	completionToleranceMs int64   = 5000
	seekBackThresholdMs   int64   = -500
	seekJumpDeltaMs       int64   = 5000
	seekJumpWindowMs      int64   = 3000
	driftMinSampleMs      int64   = 10000
	driftThresholdMs      int64   = 1500
	readGapThresholdMs    int64   = 250
	sendBurstMinGapMs     int64   = 12
	sendBurstMinFrames    int64   = 5
	sendStallMaxGapMs     int64   = 80
	cpuSpikeThresholdPct  float64 = 80.0
	audioGapThresholdMs   int64   = 1000
)

type audioStatsSource interface {
	AudioStats() audio.Stats
	ResetAudioIntervalStats()
}

type positionTickSource interface {
	OnPositionTick(func(spotify.PositionTick))
}

type senderStatsSource interface {
	Stats() senderStats
	ResetIntervalStats()
}

// BenchmarkStore persists and queries per-song playback benchmarks.
type BenchmarkStore interface {
	InsertSongBenchmark(ctx context.Context, b state.SongBenchmark) error
	ListSongBenchmarks(ctx context.Context, guildID string, limit int) ([]state.SongBenchmark, error)
}

type activeTrackBench struct {
	isExternal         bool
	trackURI           string
	trackName          string
	artists            string
	expectedDurationMs int64
	startedAt          time.Time

	playing          bool
	wasPaused        bool
	lastWallAt       time.Time
	lastSpotifyPosMs int64

	accumWallMs    int64
	accumSpotifyMs int64

	pauseCount int
	seekCount  int

	baseFramesEncoded    uint64
	baseFramesDropped    uint64
	baseUnderruns        uint64
	baseSilenceGateTrips uint64
	baseFramesSent       uint64
	baseUnderrunSkips    uint64

	cpuSamplesSum   float64
	cpuSamplesCount int
	peakCPUPct      float64
	cpuThrottledMs  int64
}

type songBenchmarkTracker struct {
	guildID   string
	log       *slog.Logger
	store     BenchmarkStore
	audioSrc  audioStatsSource
	getSender func() senderStatsSource
	nowFn     func() time.Time
	cpuReader func() (metrics.CPUSample, bool)

	mu         sync.Mutex
	closed     bool
	current    *activeTrackBench
	prevCPU    metrics.CPUSample
	hasPrevCPU bool

	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

func newSongBenchmarkTracker(
	guildID string,
	log *slog.Logger,
	store BenchmarkStore,
	audioSrc audioStatsSource,
	getSender func() senderStatsSource,
) *songBenchmarkTracker {
	return newSongBenchmarkTrackerWithDeps(
		guildID,
		log,
		store,
		audioSrc,
		getSender,
		time.Now,
		metrics.ReadContainerCPU,
		benchmarkCPUSampleEvery,
	)
}

func newSongBenchmarkTrackerWithDeps(
	guildID string,
	log *slog.Logger,
	store BenchmarkStore,
	audioSrc audioStatsSource,
	getSender func() senderStatsSource,
	nowFn func() time.Time,
	cpuReader func() (metrics.CPUSample, bool),
	cpuInterval time.Duration,
) *songBenchmarkTracker {
	if log == nil {
		log = slog.Default()
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if getSender == nil {
		getSender = func() senderStatsSource { return nil }
	}
	t := &songBenchmarkTracker{
		guildID:   guildID,
		log:       log,
		store:     store,
		audioSrc:  audioSrc,
		getSender: getSender,
		nowFn:     nowFn,
		cpuReader: cpuReader,
		stopCh:    make(chan struct{}),
	}
	if cpuReader != nil {
		if sample, ok := cpuReader(); ok {
			t.prevCPU = sample
			t.hasPrevCPU = true
		}
		if cpuInterval > 0 {
			t.wg.Add(1)
			go t.cpuLoop(cpuInterval)
		}
	}
	return t
}

func (t *songBenchmarkTracker) cpuLoop(interval time.Duration) {
	defer t.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			t.sampleCPUOnce()
		}
	}
}

func (t *songBenchmarkTracker) sampleCPUOnce() {
	if t.cpuReader == nil {
		return
	}
	sample, ok := t.cpuReader()
	if !ok {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	if t.current != nil && t.current.playing && t.hasPrevCPU {
		if pct, throttledMs, valid := metrics.ComputeCPUDelta(t.prevCPU, sample); valid {
			t.current.cpuSamplesSum += pct
			t.current.cpuSamplesCount++
			if pct > t.current.peakCPUPct {
				t.current.peakCPUPct = pct
			}
			t.current.cpuThrottledMs += throttledMs
		}
	}
	t.prevCPU = sample
	t.hasPrevCPU = true
}

func (t *songBenchmarkTracker) OnState(st *spotify.Status) {
	if st == nil {
		return
	}
	now := t.nowFn()

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	// Do not let Spotify state notifications clobber an active YouTube/SoundCloud benchmark.
	if t.current != nil && t.current.isExternal {
		t.mu.Unlock()
		return
	}

	if st.Stopped || st.Track == nil || st.Track.URI == "" {
		row, gateTrips, shouldPersist := t.finishCurrentLocked(now, "", "stopped")
		if shouldPersist {
			t.queuePersistLocked(row)
		}
		t.mu.Unlock()
		if shouldPersist {
			t.logBenchmark(row, gateTrips)
		}
		return
	}

	var completedRow state.SongBenchmark
	var gateTrips uint64
	var shouldPersist bool

	if t.current != nil && t.current.trackURI != st.Track.URI {
		completedRow, gateTrips, shouldPersist = t.finishCurrentLocked(now, "", "skipped")
	}

	isPlaying := !st.Stopped && !st.Paused && !st.Buffering
	if t.current == nil {
		t.startTrackLocked(st, now, isPlaying)
	} else {
		if st.Track.Name != "" {
			t.current.trackName = st.Track.Name
		}
		if len(st.Track.Artists) > 0 {
			t.current.artists = strings.Join(st.Track.Artists, ", ")
		}
		if st.Track.DurationMs > 0 {
			t.current.expectedDurationMs = int64(st.Track.DurationMs)
		}
		advanceProgressLocked(t.current, now, st.Track.PositionMs, isPlaying, st.Paused)
	}
	if shouldPersist {
		t.queuePersistLocked(completedRow)
	}
	t.mu.Unlock()

	if shouldPersist {
		t.logBenchmark(completedRow, gateTrips)
	}
}

func (t *songBenchmarkTracker) OnPositionTick(tick spotify.PositionTick) {
	if tick.TrackURI == "" {
		return
	}
	now := t.nowFn()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.current == nil || t.current.isExternal || t.current.trackURI != tick.TrackURI {
		return
	}
	if tick.DurationMs > 0 {
		t.current.expectedDurationMs = int64(tick.DurationMs)
	}
	isPlaying := !tick.Paused && !tick.Loading
	advanceProgressLocked(t.current, now, tick.PositionMs, isPlaying, tick.Paused)
}

// OnExternalStart begins benchmarking a YouTube or SoundCloud track.
// Any active Spotify or prior external track benchmark is flushed cleanly first.
func (t *songBenchmarkTracker) OnExternalStart(item state.QueueItem, startPosMs int64, paused bool) {
	if item.URL == "" {
		return
	}
	if startPosMs < 0 {
		startPosMs = 0
	}
	now := t.nowFn()

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}

	var completedRow state.SongBenchmark
	var gateTrips uint64
	var shouldPersist bool
	if t.current != nil {
		completedRow, gateTrips, shouldPersist = t.finishCurrentLocked(now, "", "skipped")
	}

	t.startExternalTrackLocked(item, startPosMs, now, paused)
	if shouldPersist {
		t.queuePersistLocked(completedRow)
	}
	t.mu.Unlock()

	if shouldPersist {
		t.logBenchmark(completedRow, gateTrips)
	}
}

// OnExternalProgress records a periodic position heartbeat for the active YouTube/SoundCloud track.
func (t *songBenchmarkTracker) OnExternalProgress(trackURL string, posMs int64) {
	if trackURL == "" {
		return
	}
	if posMs < 0 {
		posMs = 0
	}
	now := t.nowFn()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.current == nil || !t.current.isExternal || t.current.trackURI != trackURL {
		return
	}
	if !t.current.playing {
		return
	}
	advanceProgressLocked(t.current, now, posMs, true, false)
}

// OnExternalPause records a pause on the active YouTube/SoundCloud track so paused wall time
// is excluded from playback drift.
func (t *songBenchmarkTracker) OnExternalPause(trackURL string, posMs int64) {
	if trackURL == "" {
		return
	}
	if posMs < 0 {
		posMs = 0
	}
	now := t.nowFn()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.current == nil || !t.current.isExternal || t.current.trackURI != trackURL {
		return
	}
	advanceProgressLocked(t.current, now, posMs, false, true)
}

// OnExternalResume records resuming a paused YouTube/SoundCloud track without starting a duplicate row.
func (t *songBenchmarkTracker) OnExternalResume(trackURL string, posMs int64) {
	if trackURL == "" {
		return
	}
	if posMs < 0 {
		posMs = 0
	}
	now := t.nowFn()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.current == nil || !t.current.isExternal || t.current.trackURI != trackURL {
		return
	}
	advanceProgressLocked(t.current, now, posMs, true, false)
}

// OnExternalSeek records a user seek on the active YouTube/SoundCloud track without injecting fake drift
// or creating a duplicate benchmark row.
func (t *songBenchmarkTracker) OnExternalSeek(trackURL string, prevPosMs, newPosMs int64, isPlaying bool) {
	if trackURL == "" {
		return
	}
	if prevPosMs < 0 {
		prevPosMs = 0
	}
	if newPosMs < 0 {
		newPosMs = 0
	}
	now := t.nowFn()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.current == nil || !t.current.isExternal || t.current.trackURI != trackURL {
		return
	}
	cur := t.current
	if cur.playing && !cur.lastWallAt.IsZero() {
		wallDeltaMs := now.Sub(cur.lastWallAt).Milliseconds()
		if wallDeltaMs < 0 {
			wallDeltaMs = 0
		}
		mediaDeltaMs := prevPosMs - cur.lastSpotifyPosMs
		if !isSeekTransition(wallDeltaMs, mediaDeltaMs) && mediaDeltaMs > 0 {
			cur.accumWallMs += wallDeltaMs
			cur.accumSpotifyMs += mediaDeltaMs
		} else if wallDeltaMs > 0 && prevPosMs <= cur.lastSpotifyPosMs {
			// Handle did not emit a new PCM position before stop; keep wall & media balanced.
			cur.accumWallMs += wallDeltaMs
			cur.accumSpotifyMs += wallDeltaMs
		}
	}
	cur.seekCount++
	cur.lastSpotifyPosMs = newPosMs
	cur.playing = isPlaying
	cur.wasPaused = !isPlaying
	if isPlaying {
		cur.lastWallAt = now
	} else {
		cur.lastWallAt = time.Time{}
	}
}

// OnExternalDraining locks in active playback wall/media time at stream EOF so prebuffer tail-drain
// wait does not introduce artificial speed drift while final Opus frames finish sending.
func (t *songBenchmarkTracker) OnExternalDraining(trackURL string, eofPosMs int64) {
	if trackURL == "" {
		return
	}
	if eofPosMs < 0 {
		eofPosMs = 0
	}
	now := t.nowFn()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.current == nil || !t.current.isExternal || t.current.trackURI != trackURL {
		return
	}
	cur := t.current
	if cur.playing && !cur.lastWallAt.IsZero() {
		wallDeltaMs := now.Sub(cur.lastWallAt).Milliseconds()
		if wallDeltaMs < 0 {
			wallDeltaMs = 0
		}
		cur.accumWallMs += wallDeltaMs
		if eofPosMs > cur.lastSpotifyPosMs {
			cur.accumSpotifyMs += eofPosMs - cur.lastSpotifyPosMs
			cur.lastSpotifyPosMs = eofPosMs
		} else {
			cur.accumSpotifyMs += wallDeltaMs
			cur.lastSpotifyPosMs += wallDeltaMs
		}
	}
	cur.playing = false
	cur.lastWallAt = time.Time{}
}

// OnExternalEnd finalizes and persists the active YouTube/SoundCloud benchmark row.
func (t *songBenchmarkTracker) OnExternalEnd(trackURL string, finalPosMs int64, reason string) {
	if trackURL == "" {
		return
	}
	if finalPosMs < 0 {
		finalPosMs = 0
	}
	if reason == "" {
		reason = "stopped"
	}
	now := t.nowFn()

	t.mu.Lock()
	if t.closed || t.current == nil || !t.current.isExternal || t.current.trackURI != trackURL {
		t.mu.Unlock()
		return
	}
	cur := t.current
	if cur.playing && !cur.lastWallAt.IsZero() {
		wallDeltaMs := now.Sub(cur.lastWallAt).Milliseconds()
		if wallDeltaMs < 0 {
			wallDeltaMs = 0
		}
		cur.accumWallMs += wallDeltaMs
		if finalPosMs > cur.lastSpotifyPosMs {
			cur.accumSpotifyMs += finalPosMs - cur.lastSpotifyPosMs
			cur.lastSpotifyPosMs = finalPosMs
		} else {
			cur.accumSpotifyMs += wallDeltaMs
			cur.lastSpotifyPosMs += wallDeltaMs
		}
		cur.playing = false
		cur.lastWallAt = time.Time{}
	}
	row, gateTrips, shouldPersist := t.finishCurrentLocked(now, reason, reason)
	if shouldPersist {
		t.queuePersistLocked(row)
	}
	t.mu.Unlock()

	if shouldPersist {
		t.logBenchmark(row, gateTrips)
	}
}

func (t *songBenchmarkTracker) Close(reason string) {
	t.stopOnce.Do(func() {
		close(t.stopCh)

		now := t.nowFn()
		t.mu.Lock()
		t.closed = true
		if reason == "" {
			reason = "disconnected"
		}
		row, gateTrips, shouldPersist := t.finishCurrentLocked(now, reason, reason)
		t.mu.Unlock()

		t.wg.Wait()
		if shouldPersist {
			t.logBenchmark(row, gateTrips)
			t.persistBenchmark(row)
		}
	})
}

func (t *songBenchmarkTracker) startTrackLocked(st *spotify.Status, now time.Time, isPlaying bool) {
	if t.audioSrc != nil {
		t.audioSrc.ResetAudioIntervalStats()
	}
	if sender := t.getSender(); sender != nil {
		sender.ResetIntervalStats()
	}

	var as audio.Stats
	if t.audioSrc != nil {
		as = t.audioSrc.AudioStats()
	}
	var ss senderStats
	if sender := t.getSender(); sender != nil {
		ss = sender.Stats()
	}

	if t.cpuReader != nil {
		if sample, ok := t.cpuReader(); ok {
			t.prevCPU = sample
			t.hasPrevCPU = true
		}
	}

	var lastWallAt time.Time
	if isPlaying {
		lastWallAt = now
	}
	t.current = &activeTrackBench{
		trackURI:             st.Track.URI,
		trackName:            st.Track.Name,
		artists:              strings.Join(st.Track.Artists, ", "),
		expectedDurationMs:   int64(st.Track.DurationMs),
		startedAt:            now,
		playing:              isPlaying,
		wasPaused:            st.Paused,
		lastWallAt:           lastWallAt,
		lastSpotifyPosMs:     st.Track.PositionMs,
		baseFramesEncoded:    as.FramesEncoded,
		baseFramesDropped:    as.FramesDropped,
		baseUnderruns:        as.Underruns,
		baseSilenceGateTrips: as.SilenceGateTrips,
		baseFramesSent:       ss.FramesSent,
		baseUnderrunSkips:    ss.UnderrunSkips,
	}
}

func (t *songBenchmarkTracker) startExternalTrackLocked(item state.QueueItem, startPosMs int64, now time.Time, paused bool) {
	if t.audioSrc != nil {
		t.audioSrc.ResetAudioIntervalStats()
	}
	if sender := t.getSender(); sender != nil {
		sender.ResetIntervalStats()
	}

	var as audio.Stats
	if t.audioSrc != nil {
		as = t.audioSrc.AudioStats()
	}
	var ss senderStats
	if sender := t.getSender(); sender != nil {
		ss = sender.Stats()
	}

	if t.cpuReader != nil {
		if sample, ok := t.cpuReader(); ok {
			t.prevCPU = sample
			t.hasPrevCPU = true
		}
	}

	isPlaying := !paused
	var lastWallAt time.Time
	if isPlaying {
		lastWallAt = now
	}
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = item.URL
	}
	t.current = &activeTrackBench{
		isExternal:           true,
		trackURI:             item.URL,
		trackName:            title,
		artists:              externalBenchmarkArtist(item),
		expectedDurationMs:   item.DurationMs,
		startedAt:            now,
		playing:              isPlaying,
		wasPaused:            paused,
		lastWallAt:           lastWallAt,
		lastSpotifyPosMs:     startPosMs,
		baseFramesEncoded:    as.FramesEncoded,
		baseFramesDropped:    as.FramesDropped,
		baseUnderruns:        as.Underruns,
		baseSilenceGateTrips: as.SilenceGateTrips,
		baseFramesSent:       ss.FramesSent,
		baseUnderrunSkips:    ss.UnderrunSkips,
	}
}

func externalBenchmarkArtist(item state.QueueItem) string {
	if artist := strings.TrimSpace(item.Artist); artist != "" {
		return artist
	}
	label := media.Source(item.Source).Label()
	if label == "" {
		return "External"
	}
	return strings.ToUpper(label[:1]) + label[1:]
}

func advanceProgressLocked(cur *activeTrackBench, now time.Time, spotifyPosMs int64, isPlaying, isPaused bool) {
	if isPaused && !cur.wasPaused {
		cur.pauseCount++
	}
	cur.wasPaused = isPaused

	if cur.playing && !cur.lastWallAt.IsZero() {
		wallDeltaMs := now.Sub(cur.lastWallAt).Milliseconds()
		if wallDeltaMs < 0 {
			wallDeltaMs = 0
		}
		spotifyDeltaMs := spotifyPosMs - cur.lastSpotifyPosMs
		if isSeekTransition(wallDeltaMs, spotifyDeltaMs) {
			cur.seekCount++
		} else {
			cur.accumWallMs += wallDeltaMs
			if spotifyDeltaMs > 0 {
				cur.accumSpotifyMs += spotifyDeltaMs
			}
		}
	}

	cur.lastSpotifyPosMs = spotifyPosMs
	cur.playing = isPlaying
	if isPlaying {
		cur.lastWallAt = now
	} else {
		cur.lastWallAt = time.Time{}
	}
}

func isSeekTransition(wallDeltaMs, spotifyDeltaMs int64) bool {
	if spotifyDeltaMs < seekBackThresholdMs {
		return true
	}
	diff := spotifyDeltaMs - wallDeltaMs
	if diff < 0 {
		diff = -diff
	}
	return wallDeltaMs < seekJumpWindowMs && diff > seekJumpDeltaMs
}

func (t *songBenchmarkTracker) finishCurrentLocked(
	now time.Time,
	forcedReason string,
	fallbackReason string,
) (state.SongBenchmark, uint64, bool) {
	cur := t.current
	t.current = nil
	if cur == nil {
		return state.SongBenchmark{}, 0, false
	}

	endReason := forcedReason
	var wallSinceLast int64
	if cur.playing && !cur.lastWallAt.IsZero() {
		wallSinceLast = now.Sub(cur.lastWallAt).Milliseconds()
		if wallSinceLast < 0 {
			wallSinceLast = 0
		}
	}

	remainingSpotify := cur.expectedDurationMs - cur.lastSpotifyPosMs
	reachedEndNaturally := cur.playing &&
		cur.expectedDurationMs > 0 &&
		cur.lastSpotifyPosMs >= 0 &&
		remainingSpotify >= 0 &&
		cur.lastSpotifyPosMs+wallSinceLast >= cur.expectedDurationMs-completionToleranceMs &&
		cur.accumWallMs+wallSinceLast >= minCompletionWallMs

	if endReason == "" && reachedEndNaturally {
		cur.accumWallMs += wallSinceLast
		cur.accumSpotifyMs += remainingSpotify
		endReason = "completed"
	} else {
		if wallSinceLast > 0 {
			cur.accumWallMs += wallSinceLast
			spTail := wallSinceLast
			if cur.expectedDurationMs > 0 && remainingSpotify >= 0 && spTail > remainingSpotify {
				spTail = remainingSpotify
			}
			cur.accumSpotifyMs += spTail
		}
		if endReason == "" {
			endReason = fallbackReason
		}
	}

	if cur.accumWallMs < minPersistWallMs {
		return state.SongBenchmark{}, 0, false
	}

	var as audio.Stats
	if t.audioSrc != nil {
		as = t.audioSrc.AudioStats()
	}
	var ss senderStats
	if sender := t.getSender(); sender != nil {
		ss = sender.Stats()
	}

	framesEncoded := int64(safeDeltaUint64(as.FramesEncoded, cur.baseFramesEncoded))
	framesDropped := int64(safeDeltaUint64(as.FramesDropped, cur.baseFramesDropped))
	underruns := int64(safeDeltaUint64(as.Underruns, cur.baseUnderruns))
	gateTrips := safeDeltaUint64(as.SilenceGateTrips, cur.baseSilenceGateTrips)
	framesSent := int64(safeDeltaUint64(ss.FramesSent, cur.baseFramesSent))
	underrunSkips := int64(safeDeltaUint64(ss.UnderrunSkips, cur.baseUnderrunSkips))

	var minQ, maxQ int
	if as.HasQueueStats {
		minQ = as.MinQueueLen
		maxQ = as.MaxQueueLen
	}

	var avgCPU float64
	if cur.cpuSamplesCount > 0 {
		avgCPU = cur.cpuSamplesSum / float64(cur.cpuSamplesCount)
	}

	driftMs := cur.accumWallMs - cur.accumSpotifyMs
	speedRatio := 1.0
	if cur.accumWallMs > 0 && cur.accumSpotifyMs > 0 {
		speedRatio = float64(cur.accumSpotifyMs) / float64(cur.accumWallMs)
	}

	row := state.SongBenchmark{
		GuildID:            t.guildID,
		TrackURI:           cur.trackURI,
		TrackName:          cur.trackName,
		Artists:            cur.artists,
		ExpectedDurationMs: cur.expectedDurationMs,
		PlayedSpotifyMs:    cur.accumSpotifyMs,
		ActualWallMs:       cur.accumWallMs,
		DriftMs:            driftMs,
		SpeedRatio:         speedRatio,
		FramesEncoded:      framesEncoded,
		FramesSent:         framesSent,
		FramesDropped:      framesDropped,
		Underruns:          underruns,
		UnderrunSkips:      underrunSkips,
		MaxReadGapMs:       as.MaxReadGapMs,
		MinSendGapMs:       ss.MinSendGapMs,
		MaxSendGapMs:       ss.MaxSendGapMs,
		MinQueueDepth:      minQ,
		MaxQueueDepth:      maxQ,
		AvgCPUPct:          avgCPU,
		PeakCPUPct:         cur.peakCPUPct,
		CPUThrottledMs:     cur.cpuThrottledMs,
		PauseCount:         cur.pauseCount,
		SeekCount:          cur.seekCount,
		EndReason:          endReason,
		StartedAt:          cur.startedAt,
		EndedAt:            now,
	}
	row.Anomaly = classifyBenchmarkAnomaly(row)
	return row, gateTrips, true
}

func safeDeltaUint64(cur, base uint64) uint64 {
	if cur >= base {
		return cur - base
	}
	return 0
}

func classifyBenchmarkAnomaly(b state.SongBenchmark) string {
	var flags []string
	absDrift := b.DriftMs
	if absDrift < 0 {
		absDrift = -absDrift
	}
	if b.ActualWallMs >= driftMinSampleMs && b.PlayedSpotifyMs >= driftMinSampleMs && absDrift >= driftThresholdMs {
		flags = append(flags, "speed_drift")
	}
	if b.Underruns > 0 {
		flags = append(flags, "underruns")
	}
	if b.FramesDropped > 0 {
		flags = append(flags, "dropped")
	}
	if b.MaxReadGapMs >= readGapThresholdMs {
		flags = append(flags, "read_gap")
	}
	if b.FramesSent > sendBurstMinFrames && b.MinSendGapMs > 0 && b.MinSendGapMs < sendBurstMinGapMs {
		flags = append(flags, "send_burst")
	}
	if b.MaxSendGapMs >= sendStallMaxGapMs {
		flags = append(flags, "send_stall")
	}
	if b.ActualWallMs >= driftMinSampleMs && b.PauseCount == 0 && b.FramesEncoded > 0 &&
		(b.ActualWallMs-b.FramesEncoded*20) >= audioGapThresholdMs {
		flags = append(flags, "audio_gap")
	}
	if b.PeakCPUPct >= cpuSpikeThresholdPct {
		flags = append(flags, "cpu_spike")
	}
	if b.CPUThrottledMs > 0 {
		flags = append(flags, "cpu_throttled")
	}
	return strings.Join(flags, ",")
}

func (t *songBenchmarkTracker) logBenchmark(row state.SongBenchmark, silenceGateTrips uint64) {
	attrs := []any{
		slog.String("guild_id", row.GuildID),
		slog.String("track_uri", row.TrackURI),
		slog.String("track_name", row.TrackName),
		slog.String("artists", row.Artists),
		slog.Int64("expected_ms", row.ExpectedDurationMs),
		slog.Int64("spotify_ms", row.PlayedSpotifyMs),
		slog.Int64("actual_wall_ms", row.ActualWallMs),
		slog.Int64("drift_ms", row.DriftMs),
		slog.String("speed_ratio", fmt.Sprintf("%.4f", row.SpeedRatio)),
		slog.Int64("frames_encoded", row.FramesEncoded),
		slog.Int64("frames_sent", row.FramesSent),
		slog.Int64("frames_dropped", row.FramesDropped),
		slog.Int64("underruns", row.Underruns),
		slog.Int64("underrun_skips", row.UnderrunSkips),
		slog.Uint64("silence_gate_trips", silenceGateTrips),
		slog.Int64("max_read_gap_ms", row.MaxReadGapMs),
		slog.Int64("min_send_gap_ms", row.MinSendGapMs),
		slog.Int64("max_send_gap_ms", row.MaxSendGapMs),
		slog.Int("min_queue", row.MinQueueDepth),
		slog.Int("max_queue", row.MaxQueueDepth),
		slog.String("avg_cpu_pct", fmt.Sprintf("%.1f", row.AvgCPUPct)),
		slog.String("peak_cpu_pct", fmt.Sprintf("%.1f", row.PeakCPUPct)),
		slog.Int64("cpu_throttled_ms", row.CPUThrottledMs),
		slog.Int("pauses", row.PauseCount),
		slog.Int("seeks", row.SeekCount),
		slog.String("end_reason", row.EndReason),
		slog.String("anomaly", row.Anomaly),
	}
	if row.Anomaly != "" {
		t.log.Warn("song playback benchmark anomaly detected", attrs...)
	} else {
		t.log.Info("song playback benchmark", attrs...)
	}
}

func (t *songBenchmarkTracker) persistBenchmark(row state.SongBenchmark) {
	if t.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), benchmarkPersistTimeout)
	defer cancel()
	if err := t.store.InsertSongBenchmark(ctx, row); err != nil {
		t.log.Warn("failed persisting song benchmark", slog.String("track_uri", row.TrackURI), slog.Any("err", err))
	}
}

// queuePersistLocked schedules async benchmark persistence while holding t.mu so
// t.wg.Add(1) is strictly ordered before Close sets t.closed = true and calls t.wg.Wait().
func (t *songBenchmarkTracker) queuePersistLocked(row state.SongBenchmark) {
	if t.store == nil || t.closed {
		return
	}
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		t.persistBenchmark(row)
	}()
}
