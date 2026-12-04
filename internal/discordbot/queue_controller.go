package discordbot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

const (
	defaultStreamCacheTTL  = 3 * time.Hour
	streamCacheMaxEntries  = 128
	prewarmResolveTimeout  = 15 * time.Second
	defaultExtPosInterval  = 5 * time.Second
	extStatePersistTimeout = 2 * time.Second
)

const errSpotifyAudioOnlyMsg = "Spotify tracks require a linked Spotify Premium account. Run `/link` and `/join force:true` to enable Spotify playback — SoundCloud links, YouTube links (auto-matched to SoundCloud), or search queries work without linking."

// QueueStore persists per-guild unified playback queue items and external playback state in SQLite.
type QueueStore interface {
	Enqueue(ctx context.Context, item state.QueueItem) (state.QueueItem, error)
	EnqueueFront(ctx context.Context, item state.QueueItem) (state.QueueItem, error)
	ListQueue(ctx context.Context, guildID string) ([]state.QueueItem, error)
	QueueCount(ctx context.Context, guildID string) (int, error)
	PopNextQueueItem(ctx context.Context, guildID string) (*state.QueueItem, error)
	RemoveQueueItemAt(ctx context.Context, guildID string, position int) (*state.QueueItem, error)
	MoveQueueItem(ctx context.Context, guildID string, fromPos, toPos int) (*state.QueueItem, error)
	ShuffleQueue(ctx context.Context, guildID string) (int, error)
	ClearQueue(ctx context.Context, guildID string) (int64, error)
	UpdateExternalPlayback(ctx context.Context, guildID string, item *state.QueueItem, positionMs int64, wasPlaying, paused bool) error
	UpdateExternalPosition(ctx context.Context, guildID string, positionMs int64) error
}

// MediaResolver resolves SoundCloud tracks/playlists, YouTube metadata, and direct stream URLs.
type MediaResolver interface {
	Resolve(ctx context.Context, target string, hintSource media.Source) (*media.ResolvedTrack, error)
	ResolveInput(ctx context.Context, rawInput string, maxPlaylist int) ([]media.ResolvedTrack, bool, error)
	ResolveStream(ctx context.Context, trackURL string) (string, map[string]string, error)
}

// MediaPlayer streams SoundCloud audio into a PulseAudio sink.
type MediaPlayer interface {
	Start(
		parentCtx context.Context,
		sinkName string,
		trackURL string,
		initialVolume int,
		onFinish func(naturalEOF bool, err error),
	) (*media.PlaybackHandle, error)
	StartWithOptions(
		parentCtx context.Context,
		opts media.StartOptions,
		onFinish func(naturalEOF bool, err error),
	) (*media.PlaybackHandle, error)
}

type youtubeMetadataResolver interface {
	ResolveYouTubeMetadata(ctx context.Context, rawURL string, maxPlaylist int) ([]media.ResolvedTrack, bool, error)
}

type soundCloudSearchResolver interface {
	ResolveSoundCloudSearch(ctx context.Context, query string) (*media.ResolvedTrack, error)
}

type spotifySearchSession interface {
	SearchSpotifyTrack(ctx context.Context, title, artist string, expectedDurationMs int64) (*spotify.QueueResult, error)
}

type spotifyQueueSession interface {
	PulseSinkName() string
	ResolveSpotifyItem(ctx context.Context, rawInput string) (*spotify.QueueResult, error)
	PlayTrackURI(ctx context.Context, uri string) error
	ResetAudioBuffer()
	ResetAudioBufferForStop()
}

type spotifyPauseMuteSession interface {
	PauseSpotifyOnly(ctx context.Context) error
	SetSpotifyAudioMuted(ctx context.Context, muted bool) error
}

type spotifySeekSession interface {
	Seek(ctx context.Context, positionMs int64) error
}

type audioOnlySessionChecker interface {
	IsAudioOnly() bool
}

type externalBenchmarkHooks interface {
	OnExternalStart(item state.QueueItem, startPosMs int64, paused bool)
	OnExternalProgress(trackURL string, posMs int64)
	OnExternalPause(trackURL string, posMs int64)
	OnExternalResume(trackURL string, posMs int64)
	OnExternalSeek(trackURL string, prevPosMs, newPosMs int64, isPlaying bool)
	OnExternalDraining(trackURL string, eofPosMs int64)
	OnExternalEnd(trackURL string, finalPosMs int64, reason string)
}

func isAudioOnlySession(spSess spotify.Session) bool {
	if spSess == nil {
		return false
	}
	ao, ok := spSess.(audioOnlySessionChecker)
	return ok && ao != nil && ao.IsAudioOnly()
}

type playbackMode int

const (
	modeSpotifyContext playbackMode = iota
	modeQueueSpotify
	modeQueueExternal
)

type extStartKind int

const (
	extStartFresh extStartKind = iota
	extStartResume
	extStartSeek
)

type spotifyResumeSnapshot struct {
	contextURI  string
	trackURI    string
	positionMs  int64
	wasPlaying  bool
	advanceNext bool
}

type cachedStreamEntry struct {
	streamURL   string
	httpHeaders map[string]string
	resolvedAt  time.Time
}

// ExternalNowPlaying describes the currently active (playing or paused) SoundCloud track.
type ExternalNowPlaying struct {
	Item       state.QueueItem
	PositionMs int64
	Volume     int
	Paused     bool
}

// QueueAddResult describes the outcome of a /que command (single track or expanded playlist).
type QueueAddResult struct {
	Item               state.QueueItem
	TrackCount         int
	SkippedCount       int
	IsPlaylist         bool
	Truncated          bool
	MatchedFromYouTube bool
	PlayNext           bool
	StartedNow         bool
	QueuePosition      int // 1-based position if queued; 0 if started immediately
}

// QueueView holds the live queue snapshot for /queue.
type QueueView struct {
	ExternalPlaying *ExternalNowPlaying
	QueueSpotify    *state.QueueItem
	Upcoming        []state.QueueItem
	WillResumeSpot  bool
}

type queueCoordinator struct {
	guildID  string
	store    QueueStore
	spSess   spotify.Session
	resolver MediaResolver
	player   MediaPlayer
	bench       externalBenchmarkHooks
	onChange    func()
	onTrackPlay func(state.QueueItem)
	log         *slog.Logger

	ctx            context.Context
	cancel         context.CancelFunc
	tailDrainWait  time.Duration
	streamCacheTTL time.Duration
	extPosInterval time.Duration
	extPosFn       func(*media.PlaybackHandle) int64 // optional test seam for simulating live playback position
	bgWG           sync.WaitGroup

	transitionMu sync.Mutex // serializes playback transitions (start/stop/skip/pause/resume/seek/handoff)

	streamCacheMu sync.Mutex
	streamCache   map[string]cachedStreamEntry

	prewarmMu     sync.Mutex
	prewarmCancel context.CancelFunc
	prewarmURL    string

	mu                  sync.Mutex // protects state fields below
	closed              bool
	mode                playbackMode
	volume              int
	currentItem         *state.QueueItem
	externalHandle      *media.PlaybackHandle
	externalGen         uint64
	externalPaused      bool
	externalPausedMs    int64
	externalPosStop     context.CancelFunc
	savedSpotify        *spotifyResumeSnapshot
	history             []state.QueueItem
	consecErrors        int
	lastEnforcedPauseAt time.Time

	// Last observed Spotify context playback state (modeSpotifyContext).
	lastSpotTrackURI string
	lastSpotContext  string
	lastSpotPosMs    int64
	lastSpotDurMs    int64
	lastSpotPaused   bool

	// Observed playback tracking while playing a single queued Spotify track (modeQueueSpotify).
	queueSpotObservedPlaying bool
	queueSpotMaxPosMs        int64
	queueSpotDurMs           int64
	queueSpotStartedAt       time.Time
}

func newQueueCoordinator(
	guildID string,
	initialVolume int,
	store QueueStore,
	spSess spotify.Session,
	resolver MediaResolver,
	player MediaPlayer,
	log *slog.Logger,
) *queueCoordinator {
	if log == nil {
		log = slog.Default()
	}
	if initialVolume < 0 || initialVolume > 100 {
		initialVolume = 80
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &queueCoordinator{
		guildID:        guildID,
		store:          store,
		spSess:         spSess,
		resolver:       resolver,
		player:         player,
		log:            log.With("subsystem", "queue-coordinator", "guild_id", guildID),
		ctx:            ctx,
		cancel:         cancel,
		tailDrainWait:  1050 * time.Millisecond,
		streamCacheTTL: defaultStreamCacheTTL,
		extPosInterval: defaultExtPosInterval,
		streamCache:    make(map[string]cachedStreamEntry),
		mode:           modeSpotifyContext,
		volume:         initialVolume,
	}
}

// SetBenchmarkTracker wires per-track playback benchmarking for SoundCloud tracks.
func (q *queueCoordinator) SetBenchmarkTracker(bench externalBenchmarkHooks) {
	q.mu.Lock()
	q.bench = bench
	q.mu.Unlock()
}

func (q *queueCoordinator) benchmarkHooks() externalBenchmarkHooks {
	q.mu.Lock()
	b := q.bench
	q.mu.Unlock()
	return b
}

// SetOnChange registers a non-blocking notification callback fired when playback or queue state changes.
func (q *queueCoordinator) SetOnChange(fn func()) {
	q.mu.Lock()
	q.onChange = fn
	q.mu.Unlock()
}

func (q *queueCoordinator) notifyChange() {
	q.mu.Lock()
	fn := q.onChange
	q.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// SetOnTrackPlay registers a callback fired whenever a queued track starts playing fresh.
func (q *queueCoordinator) SetOnTrackPlay(fn func(state.QueueItem)) {
	q.mu.Lock()
	q.onTrackPlay = fn
	q.mu.Unlock()
}

func (q *queueCoordinator) notifyTrackPlay(item state.QueueItem) {
	q.mu.Lock()
	fn := q.onTrackPlay
	q.mu.Unlock()
	if fn != nil {
		fn(item)
	}
}

// Close stops any active external player, cancels background pre-warming/persistence loops,
// and prevents further transitions. Shutdown snapshots saved before Close are preserved.
func (q *queueCoordinator) Close() {
	q.cancel()
	q.cancelPrewarm()

	q.transitionMu.Lock()

	q.mu.Lock()
	q.closed = true
	handle := q.externalHandle
	curItem := q.currentItem
	wasExternalPlaying := q.mode == modeQueueExternal && curItem != nil && !q.externalPaused
	bench := q.bench
	q.externalHandle = nil
	q.externalPaused = false
	q.externalPausedMs = 0
	q.currentItem = nil
	q.mode = modeSpotifyContext
	q.stopExtPosLoopLocked()
	q.mu.Unlock()

	if wasExternalPlaying && bench != nil && handle != nil {
		bench.OnExternalProgress(curItem.URL, q.handlePositionMs(handle))
	}
	if handle != nil {
		handle.Stop()
	}
	q.setSpotifyAudioMuted(false)

	q.transitionMu.Unlock()
	q.bgWG.Wait()
}

// IsPlayingExternal returns true if a SoundCloud track is active (playing or paused).
func (q *queueCoordinator) IsPlayingExternal() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.mode == modeQueueExternal && q.currentItem != nil
}

// IsManagingQueue returns true if currently managing a DB-queued track (external or queued Spotify).
func (q *queueCoordinator) IsManagingQueue() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.mode == modeQueueExternal || q.mode == modeQueueSpotify
}

// SetVolume updates the volume level (0-100%) for active and future external playback.
func (q *queueCoordinator) SetVolume(percent int) {
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}
	q.mu.Lock()
	q.volume = percent
	handle := q.externalHandle
	q.mu.Unlock()
	if handle != nil {
		handle.SetVolume(percent)
	}
}

// ExternalStatus returns the currently active (playing or paused) YouTube/SoundCloud track, or nil.
func (q *queueCoordinator) ExternalStatus() *ExternalNowPlaying {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.mode != modeQueueExternal || q.currentItem == nil {
		return nil
	}
	cp := *q.currentItem
	posMs := q.externalPositionLocked()
	return &ExternalNowPlaying{
		Item:       cp,
		PositionMs: posMs,
		Volume:     q.volume,
		Paused:     q.externalPaused,
	}
}

// LastHistoryItem returns the most recently completed queued track (if any) and current volume.
func (q *queueCoordinator) LastHistoryItem() (*state.QueueItem, int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.history) == 0 {
		return nil, q.volume
	}
	cp := q.history[len(q.history)-1]
	return &cp, q.volume
}

func (q *queueCoordinator) handlePositionMs(h *media.PlaybackHandle) int64 {
	if h == nil {
		return 0
	}
	if q.extPosFn != nil {
		return q.extPosFn(h)
	}
	return h.PositionMs()
}

func (q *queueCoordinator) externalPositionLocked() int64 {
	if q.externalPaused {
		return q.externalPausedMs
	}
	if q.externalHandle != nil {
		if pos := q.handlePositionMs(q.externalHandle); pos > 0 {
			return pos
		}
	}
	return q.externalPausedMs
}

// View returns a snapshot of the active track and upcoming SQLite queue for /queue.
func (q *queueCoordinator) View(ctx context.Context) (QueueView, error) {
	var upcoming []state.QueueItem
	if q.store != nil {
		var err error
		upcoming, err = q.store.ListQueue(ctx, q.guildID)
		if err != nil {
			return QueueView{}, err
		}
	}

	q.mu.Lock()
	view := QueueView{
		Upcoming:       upcoming,
		WillResumeSpot: q.savedSpotify != nil && q.savedSpotify.wasPlaying,
	}
	if q.mode == modeQueueExternal && q.currentItem != nil {
		cp := *q.currentItem
		view.ExternalPlaying = &ExternalNowPlaying{
			Item:       cp,
			PositionMs: q.externalPositionLocked(),
			Volume:     q.volume,
			Paused:     q.externalPaused,
		}
	} else if q.mode == modeQueueSpotify && q.currentItem != nil {
		cp := *q.currentItem
		view.QueueSpotify = &cp
	}
	q.mu.Unlock()

	return view, nil
}

// RemoveAt removes the 1-based position-th item from the SQLite queue.
func (q *queueCoordinator) RemoveAt(ctx context.Context, position int) (*state.QueueItem, error) {
	if q.store == nil {
		return nil, fmt.Errorf("queue storage is unavailable")
	}
	removed, err := q.store.RemoveQueueItemAt(ctx, q.guildID, position)
	if err == nil && removed != nil && position == 1 {
		q.triggerPrewarm()
	}
	return removed, err
}

// Move reorders the 1-based fromPos item to 1-based toPos and refreshes head pre-warming if needed.
func (q *queueCoordinator) Move(ctx context.Context, fromPos, toPos int) (*state.QueueItem, error) {
	if q.store == nil {
		return nil, fmt.Errorf("queue storage is unavailable")
	}
	moved, err := q.store.MoveQueueItem(ctx, q.guildID, fromPos, toPos)
	if err != nil || moved == nil {
		return moved, err
	}
	if fromPos == 1 || toPos == 1 {
		q.triggerPrewarm()
	}
	return moved, nil
}

// Shuffle randomly reorders all upcoming queue items and refreshes head pre-warming.
func (q *queueCoordinator) Shuffle(ctx context.Context) (int, error) {
	if q.store == nil {
		return 0, fmt.Errorf("queue storage is unavailable")
	}
	n, err := q.store.ShuffleQueue(ctx, q.guildID)
	if err == nil && n > 0 {
		q.triggerPrewarm()
	}
	return n, err
}

// Clear removes all upcoming items from the SQLite queue.
func (q *queueCoordinator) Clear(ctx context.Context) (int64, error) {
	if q.store == nil {
		return 0, fmt.Errorf("queue storage is unavailable")
	}
	q.cancelPrewarm()
	return q.store.ClearQueue(ctx, q.guildID)
}

// ClearExternalState clears persisted external playback metadata in SQLite (e.g. on /leave).
func (q *queueCoordinator) ClearExternalState(ctx context.Context) {
	q.clearExternalPersistence(ctx)
}

// EnqueueInput resolves a Spotify/YouTube/SoundCloud URL, playlist, or search query, appends it to SQLite,
// and starts playback immediately if nothing is currently playing.
func (q *queueCoordinator) EnqueueInput(ctx context.Context, rawInput, requestedBy string) (*QueueAddResult, error) {
	return q.Enqueue(ctx, rawInput, requestedBy, false)
}

// Enqueue resolves a Spotify/YouTube/SoundCloud URL, playlist, or search query, stores it in SQLite
// (at the front when playNext is true), and starts playback immediately if nothing is currently playing.
func (q *queueCoordinator) Enqueue(ctx context.Context, rawInput, requestedBy string, playNext bool) (*QueueAddResult, error) {
	if q.store == nil {
		return nil, fmt.Errorf("queue storage is unavailable")
	}

	src, normalized, _, err := media.ClassifyInput(rawInput)
	if err != nil {
		return nil, err
	}

	var (
		items              []state.QueueItem
		isPlaylist         bool
		truncated          bool
		matchedFromYouTube bool
		skippedCount       int
	)

	switch src {
	case media.SourceSpotify:
		if isAudioOnlySession(q.spSess) {
			return nil, errors.New(errSpotifyAudioOnlyMsg)
		}
		sq, ok := q.spSess.(spotifyQueueSession)
		if !ok || sq == nil {
			// Fallback to direct Spotify Queue if session does not support unified resolution (e.g., mocks).
			res, qErr := q.spSess.Queue(ctx, rawInput)
			if qErr != nil {
				if errors.Is(qErr, spotify.ErrNotLinked) {
					return nil, errors.New(errSpotifyAudioOnlyMsg)
				}
				return nil, qErr
			}
			return &QueueAddResult{
				Item: state.QueueItem{
					GuildID:     q.guildID,
					Source:      string(media.SourceSpotify),
					URL:         res.URI,
					Title:       res.Title,
					Artist:      strings.Join(res.Artists, ", "),
					DurationMs:  res.DurationMs,
					RequestedBy: requestedBy,
				},
				TrackCount: 1,
				PlayNext:   playNext,
				StartedNow: res.StartedDirect,
			}, nil
		}
		res, rErr := sq.ResolveSpotifyItem(ctx, normalized)
		if rErr != nil {
			if errors.Is(rErr, spotify.ErrNotLinked) {
				return nil, errors.New(errSpotifyAudioOnlyMsg)
			}
			return nil, rErr
		}
		item := state.QueueItem{
			GuildID:      q.guildID,
			Source:       string(media.SourceSpotify),
			URL:          res.URI,
			Title:        res.Title,
			Artist:       strings.Join(res.Artists, ", "),
			DurationMs:   res.DurationMs,
			ThumbnailURL: res.ThumbnailURL,
			RequestedBy:  requestedBy,
		}
		if item.Title == "" {
			item.Title = res.URI
		}
		items = []state.QueueItem{item}

	case media.SourceSoundCloud:
		if q.resolver == nil {
			return nil, fmt.Errorf("SoundCloud resolver is unavailable")
		}
		resolvedTracks, playlistFlag, rErr := q.resolver.ResolveInput(ctx, rawInput, media.DefaultMaxPlaylistTracks)
		if rErr != nil {
			return nil, rErr
		}
		if len(resolvedTracks) == 0 {
			return nil, fmt.Errorf("no matching tracks found")
		}
		isPlaylist = playlistFlag
		truncated = isPlaylist && len(resolvedTracks) >= media.DefaultMaxPlaylistTracks
		items = make([]state.QueueItem, 0, len(resolvedTracks))
		for _, rt := range resolvedTracks {
			if rt.StreamURL != "" {
				q.cacheStream(rt.URL, rt.StreamURL, rt.HTTPHeaders, rt.ResolvedAt)
			}
			trackSource := rt.Source
			if trackSource == "" {
				trackSource = media.SourceSoundCloud
			}
			items = append(items, state.QueueItem{
				GuildID:      q.guildID,
				Source:       string(trackSource),
				URL:          rt.URL,
				Title:        rt.Title,
				Artist:       rt.Artist,
				DurationMs:   rt.DurationMs,
				ThumbnailURL: rt.ThumbnailURL,
				RequestedBy:  requestedBy,
			})
		}

	case media.SourceSearch:
		item, rErr := q.resolveToNonYouTubeTrack(ctx, normalized, "", 0, requestedBy, false)
		if rErr != nil {
			return nil, rErr
		}
		items = []state.QueueItem{*item}

	case media.SourceYouTube:
		if q.resolver == nil {
			return nil, fmt.Errorf("YouTube metadata resolver is unavailable")
		}
		ytMeta, ok := q.resolver.(youtubeMetadataResolver)
		if !ok || ytMeta == nil {
			return nil, fmt.Errorf("YouTube metadata resolver is unavailable")
		}
		ytTracks, playlistFlag, rErr := ytMeta.ResolveYouTubeMetadata(ctx, normalized, media.DefaultMaxPlaylistTracks)
		if rErr != nil {
			return nil, rErr
		}
		if len(ytTracks) == 0 {
			return nil, fmt.Errorf("no tracks found for YouTube link")
		}
		matchedFromYouTube = true
		isPlaylist = playlistFlag
		truncated = isPlaylist && len(ytTracks) >= media.DefaultMaxPlaylistTracks

		if len(ytTracks) == 1 {
			item, bErr := q.resolveYouTubeTrackToNonYouTube(ctx, ytTracks[0], requestedBy)
			if bErr != nil {
				return nil, bErr
			}
			items = []state.QueueItem{*item}
		} else {
			items, skippedCount = q.resolveYouTubePlaylistTracks(ctx, ytTracks, requestedBy)
			if len(items) == 0 {
				return nil, fmt.Errorf("could not match any tracks from YouTube playlist on Spotify or SoundCloud")
			}
		}

	default:
		return nil, fmt.Errorf("unsupported source %q", src)
	}

	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, fmt.Errorf("session is closed")
	}
	curMode := q.mode
	q.mu.Unlock()

	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer persistCancel()

	beforeCount, _ := q.store.QueueCount(persistCtx, q.guildID)

	var firstSaved state.QueueItem
	if playNext {
		// Insert in reverse order via EnqueueFront so multi-track playlists preserve their original order at the front.
		for i := len(items) - 1; i >= 0; i-- {
			saved, err := q.store.EnqueueFront(persistCtx, items[i])
			if err != nil {
				return nil, err
			}
			if i == 0 {
				firstSaved = saved
			}
		}
	} else {
		for i := 0; i < len(items); i++ {
			saved, err := q.store.Enqueue(persistCtx, items[i])
			if err != nil {
				return nil, err
			}
			if i == 0 {
				firstSaved = saved
			}
		}
	}

	// If idle (nothing playing on Spotify and not already managing a queue item), start immediately.
	if curMode == modeSpotifyContext {
		spotifyActive := q.isSpotifyActivelyPlaying(persistCtx)
		if !spotifyActive {
			if startErr := q.startNextFromQueueLocked(persistCtx); startErr != nil {
				return nil, startErr
			}
			q.mu.Lock()
			startedCur := q.currentItem
			q.mu.Unlock()
			startedFirst := startedCur != nil && startedCur.ID == firstSaved.ID
			queuePos := 0
			if !startedFirst {
				queuePos = beforeCount
				if queuePos < 1 {
					queuePos = 1
				}
			}
			return &QueueAddResult{
				Item:               firstSaved,
				TrackCount:         len(items),
				SkippedCount:       skippedCount,
				IsPlaylist:         isPlaylist,
				Truncated:          truncated,
				MatchedFromYouTube: matchedFromYouTube,
				PlayNext:           playNext,
				StartedNow:         startedFirst,
				QueuePosition:      queuePos,
			}, nil
		}
	}

	queuePos := beforeCount + 1
	if playNext {
		queuePos = 1
	}
	if queuePos == 1 {
		q.triggerPrewarm()
	}

	return &QueueAddResult{
		Item:               firstSaved,
		TrackCount:         len(items),
		SkippedCount:       skippedCount,
		IsPlaylist:         isPlaylist,
		Truncated:          truncated,
		MatchedFromYouTube: matchedFromYouTube,
		PlayNext:           playNext,
		StartedNow:         false,
		QueuePosition:      queuePos,
	}, nil
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (q *queueCoordinator) resolveYouTubeTrackToNonYouTube(ctx context.Context, yt media.ResolvedTrack, requestedBy string) (*state.QueueItem, error) {
	return q.resolveToNonYouTubeTrack(ctx, yt.Title, yt.Artist, yt.DurationMs, requestedBy, true)
}

func (q *queueCoordinator) resolveYouTubePlaylistTracks(ctx context.Context, ytTracks []media.ResolvedTrack, requestedBy string) ([]state.QueueItem, int) {
	const (
		maxConcurrent   = 4
		perTrackTimeout = 15 * time.Second
	)
	results := make([]*state.QueueItem, len(ytTracks))
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i, yt := range ytTracks {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(idx int, track media.ResolvedTrack) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			trackCtx, trackCancel := context.WithTimeout(ctx, perTrackTimeout)
			resolved, err := q.resolveYouTubeTrackToNonYouTube(trackCtx, track, requestedBy)
			trackCancel()
			if err != nil {
				q.log.Warn("failed matching YouTube playlist track; skipping",
					slog.Int("index", idx),
					slog.String("title", track.Title),
					slog.Any("err", err),
				)
				return
			}
			results[idx] = resolved
		}(i, yt)
	}
	wg.Wait()

	items := make([]state.QueueItem, 0, len(ytTracks))
	for _, it := range results {
		if it != nil {
			items = append(items, *it)
		}
	}
	return items, len(ytTracks) - len(items)
}

func (q *queueCoordinator) resolveToNonYouTubeTrack(
	ctx context.Context,
	title, artist string,
	durationMs int64,
	requestedBy string,
	fromYouTube bool,
) (*state.QueueItem, error) {
	var cleanTitle, cleanArtist, primaryQuery, fallbackQuery string
	if fromYouTube {
		cleanTitle, cleanArtist, primaryQuery, fallbackQuery = media.CleanYouTubeMetadata(title, artist)
	} else {
		cleanTitle = strings.TrimSpace(title)
		cleanArtist = strings.TrimSpace(artist)
		if cleanArtist == "" {
			primaryQuery = cleanTitle
			fallbackQuery = ""
		} else {
			primaryQuery = strings.TrimSpace(cleanTitle + " " + cleanArtist)
			fallbackQuery = cleanTitle
		}
	}

	if primaryQuery == "" && cleanTitle == "" {
		return nil, fmt.Errorf("no searchable track title or query")
	}

	// Priority 1 — Spotify (when session is linked and supports track search).
	audioOnly := isAudioOnlySession(q.spSess)
	spotifyTried := false
	if !audioOnly {
		if spSearcher, ok := q.spSess.(spotifySearchSession); ok && spSearcher != nil {
			spotifyTried = true
			res, err := spSearcher.SearchSpotifyTrack(ctx, cleanTitle, cleanArtist, durationMs)
			if err == nil && res != nil && res.URI != "" {
				return &state.QueueItem{
					GuildID:      q.guildID,
					Source:       string(media.SourceSpotify),
					URL:          res.URI,
					Title:        nonEmpty(res.Title, res.URI),
					Artist:       strings.Join(res.Artists, ", "),
					DurationMs:   res.DurationMs,
					ThumbnailURL: res.ThumbnailURL,
					RequestedBy:  requestedBy,
				}, nil
			}
			if err != nil {
				q.log.Debug("Spotify search did not match; falling back to SoundCloud",
					slog.String("title", cleanTitle),
					slog.String("artist", cleanArtist),
					slog.Any("err", err),
				)
			}
		}
	}

	// Priority 2 — SoundCloud fallback.
	queryLabel := nonEmpty(primaryQuery, cleanTitle)
	if q.resolver != nil {
		scQuery := queryLabel
		rt, err := q.searchSoundCloud(ctx, scQuery)
		if (err != nil || rt == nil || rt.URL == "") && fallbackQuery != "" && fallbackQuery != scQuery {
			rt, err = q.searchSoundCloud(ctx, fallbackQuery)
		}
		if err == nil && rt != nil && rt.URL != "" {
			if rt.StreamURL != "" {
				q.cacheStream(rt.URL, rt.StreamURL, rt.HTTPHeaders, rt.ResolvedAt)
			}
			return &state.QueueItem{
				GuildID:      q.guildID,
				Source:       string(media.SourceSoundCloud),
				URL:          rt.URL,
				Title:        rt.Title,
				Artist:       rt.Artist,
				DurationMs:   rt.DurationMs,
				ThumbnailURL: rt.ThumbnailURL,
				RequestedBy:  requestedBy,
			}, nil
		}
		if spotifyTried {
			return nil, fmt.Errorf("could not find a matching track for %q on Spotify or SoundCloud", queryLabel)
		}
		if err != nil {
			return nil, fmt.Errorf("could not find a matching track for %q on SoundCloud: %w", queryLabel, err)
		}
		return nil, fmt.Errorf("could not find a matching track for %q on SoundCloud", queryLabel)
	}

	if spotifyTried {
		return nil, fmt.Errorf("could not find a matching track for %q on Spotify or SoundCloud", queryLabel)
	}
	return nil, fmt.Errorf("could not find a matching track for %q on SoundCloud (resolver unavailable)", queryLabel)
}

func (q *queueCoordinator) searchSoundCloud(ctx context.Context, query string) (*media.ResolvedTrack, error) {
	qStr := strings.TrimSpace(query)
	if qStr == "" {
		return nil, fmt.Errorf("empty SoundCloud search query")
	}
	if sc, ok := q.resolver.(soundCloudSearchResolver); ok && sc != nil {
		return sc.ResolveSoundCloudSearch(ctx, qStr)
	}
	return q.resolver.Resolve(ctx, "scsearch1:"+qStr, media.SourceSoundCloud)
}

// Pause pauses the currently playing YouTube/SoundCloud or Spotify track without advancing the queue.
func (q *queueCoordinator) Pause(ctx context.Context) (string, error) {
	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return "", fmt.Errorf("session is closed")
	}
	mode := q.mode
	curItem := q.currentItem
	handle := q.externalHandle
	paused := q.externalPaused
	pausedMs := q.externalPausedMs
	q.mu.Unlock()

	if mode == modeQueueExternal {
		if curItem == nil {
			return "", fmt.Errorf("nothing is currently playing")
		}
		if paused {
			return fmt.Sprintf("**%s** is already paused at `%s`.", formatItemTitle(curItem), formatDurationMs(pausedMs)), nil
		}

		if handle != nil && handle.SupportsLiveControl() {
			if livePos, pErr := handle.Pause(ctx); pErr == nil {
				posMs := livePos
				if posMs <= 0 {
					posMs = pausedMs
				}
				posMs = clampExternalPosition(posMs, curItem.DurationMs)

				q.mu.Lock()
				q.externalPaused = true
				q.externalPausedMs = posMs
				q.stopExtPosLoopLocked()
				q.mu.Unlock()

				q.resetPipelineBufferForStop()
				q.persistExternalState(ctx, curItem, posMs, false, true)
				if bench := q.benchmarkHooks(); bench != nil {
					bench.OnExternalPause(curItem.URL, posMs)
				}
				q.notifyChange()
				return fmt.Sprintf("Paused **%s** at `%s`.", formatItemTitle(curItem), formatDurationMs(posMs)), nil
			}
		}

		posMs := pausedMs
		if handle != nil {
			if livePos := q.handlePositionMs(handle); livePos > 0 {
				posMs = livePos
			}
		}
		posMs = clampExternalPosition(posMs, curItem.DurationMs)

		q.mu.Lock()
		q.externalPaused = true
		q.externalPausedMs = posMs
		q.externalHandle = nil
		q.externalGen++ // prevent stopped handle's onFinish callback from advancing or resuming Spotify
		q.stopExtPosLoopLocked()
		q.mu.Unlock()

		if handle != nil {
			handle.Stop()
		}
		q.resetPipelineBufferForStop()
		q.persistExternalState(ctx, curItem, posMs, false, true)
		if bench := q.benchmarkHooks(); bench != nil {
			bench.OnExternalPause(curItem.URL, posMs)
		}

		return fmt.Sprintf("Paused **%s** at `%s`.", formatItemTitle(curItem), formatDurationMs(posMs)), nil
	}

	if isAudioOnlySession(q.spSess) {
		return "", fmt.Errorf("nothing is currently playing")
	}
	if err := q.spSess.Pause(ctx); err != nil {
		if errors.Is(err, spotify.ErrNotLinked) {
			return "", fmt.Errorf("nothing is currently playing")
		}
		return "", err
	}
	return "Paused playback.", nil
}

// Resume resumes a paused YouTube/SoundCloud or Spotify track from its saved position.
func (q *queueCoordinator) Resume(ctx context.Context) (string, error) {
	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return "", fmt.Errorf("session is closed")
	}
	mode := q.mode
	curItem := q.currentItem
	handle := q.externalHandle
	paused := q.externalPaused
	pausedMs := q.externalPausedMs
	gen := q.externalGen
	q.mu.Unlock()

	if mode == modeQueueExternal {
		if curItem == nil {
			return "", fmt.Errorf("nothing is currently playing")
		}
		if !paused {
			return fmt.Sprintf("**%s** is already playing.", formatItemTitle(curItem)), nil
		}
		if handle != nil && handle.SupportsLiveControl() {
			if err := handle.Resume(ctx); err == nil {
				q.mu.Lock()
				q.externalPaused = false
				q.startExtPosLoopLocked(gen)
				q.mu.Unlock()

				q.persistExternalState(ctx, curItem, pausedMs, true, false)
				if bench := q.benchmarkHooks(); bench != nil {
					bench.OnExternalResume(curItem.URL, pausedMs)
				}
				q.notifyChange()
				return fmt.Sprintf("Resumed **%s** from `%s`.", formatItemTitle(curItem), formatDurationMs(pausedMs)), nil
			}
			// Live handle failed (e.g., Chrome exited while paused); stop it and fall back to fresh start.
			q.mu.Lock()
			q.externalHandle = nil
			q.externalGen++
			q.mu.Unlock()
			handle.Stop()
		}
		if err := q.startExternalStreamLocked(ctx, *curItem, pausedMs, extStartResume, pausedMs); err != nil {
			return "", err
		}
		return fmt.Sprintf("Resumed **%s** from `%s`.", formatItemTitle(curItem), formatDurationMs(pausedMs)), nil
	}

	if isAudioOnlySession(q.spSess) {
		return "", fmt.Errorf("nothing is currently paused")
	}
	if err := q.spSess.Resume(ctx); err != nil {
		if errors.Is(err, spotify.ErrNotLinked) {
			return "", fmt.Errorf("nothing is currently paused")
		}
		return "", err
	}
	return "Resumed playback.", nil
}

// Seek jumps to positionMs within the currently active YouTube, SoundCloud, or Spotify track.
func (q *queueCoordinator) Seek(ctx context.Context, positionMs int64) (string, error) {
	if positionMs < 0 {
		positionMs = 0
	}

	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return "", fmt.Errorf("session is closed")
	}
	mode := q.mode
	curItem := q.currentItem
	handle := q.externalHandle
	paused := q.externalPaused
	pausedMs := q.externalPausedMs
	q.mu.Unlock()

	if mode == modeQueueExternal {
		if curItem == nil {
			return "", fmt.Errorf("nothing is currently playing")
		}
		targetMs := clampExternalPosition(positionMs, curItem.DurationMs)
		if paused {
			if handle != nil && handle.SupportsLiveControl() {
				_ = handle.Seek(ctx, targetMs)
			}
			q.mu.Lock()
			q.externalPausedMs = targetMs
			q.mu.Unlock()

			q.persistExternalState(ctx, curItem, targetMs, false, true)
			if bench := q.benchmarkHooks(); bench != nil {
				bench.OnExternalSeek(curItem.URL, pausedMs, targetMs, false)
			}
			return fmt.Sprintf("Seeked **%s** to `%s` (paused).", formatItemTitle(curItem), formatDurationMs(targetMs)), nil
		}

		prevPosMs := pausedMs
		if handle != nil {
			if livePos := q.handlePositionMs(handle); livePos > 0 {
				prevPosMs = livePos
			}
		}

		if handle != nil && handle.SupportsLiveControl() {
			if err := handle.Seek(ctx, targetMs); err == nil {
				q.mu.Lock()
				q.externalPausedMs = targetMs
				q.mu.Unlock()
				q.resetPipelineBuffer()
				q.persistExternalState(ctx, curItem, targetMs, true, false)
				if bench := q.benchmarkHooks(); bench != nil {
					bench.OnExternalSeek(curItem.URL, prevPosMs, targetMs, true)
				}
				q.notifyChange()
				return fmt.Sprintf("Seeked **%s** to `%s`.", formatItemTitle(curItem), formatDurationMs(targetMs)), nil
			}
		}

		q.mu.Lock()
		q.externalHandle = nil
		q.externalGen++
		q.stopExtPosLoopLocked()
		q.mu.Unlock()

		if handle != nil {
			handle.Stop()
		}

		if err := q.startExternalStreamLocked(ctx, *curItem, targetMs, extStartSeek, prevPosMs); err != nil {
			return "", err
		}
		return fmt.Sprintf("Seeked **%s** to `%s`.", formatItemTitle(curItem), formatDurationMs(targetMs)), nil
	}

	if isAudioOnlySession(q.spSess) {
		return "", fmt.Errorf("nothing is currently playing")
	}
	seeker, ok := q.spSess.(spotifySeekSession)
	if !ok || seeker == nil {
		return "", fmt.Errorf("seeking is unavailable on this session")
	}
	if err := seeker.Seek(ctx, positionMs); err != nil {
		if errors.Is(err, spotify.ErrNotLinked) {
			return "", fmt.Errorf("nothing is currently playing")
		}
		return "", err
	}
	return fmt.Sprintf("Seeked to `%s`.", formatDurationMs(positionMs)), nil
}

// RestoreExternalPlayback resumes a persisted YouTube/SoundCloud track after a container restart,
// or restores it paused at saved.ExtPositionMs when saved.ExtPaused is true.
func (q *queueCoordinator) RestoreExternalPlayback(ctx context.Context, saved state.SavedSession) error {
	if saved.ExtURL == "" || (!saved.ExtWasPlaying && !saved.ExtPaused) {
		return nil
	}

	src := saved.ExtSource
	if src == "" {
		if classified, _, _, err := media.ClassifyInput(saved.ExtURL); err == nil {
			src = string(classified)
		}
	}
	if src == string(media.SourceYouTube) {
		q.clearExternalPersistence(ctx)
		return fmt.Errorf("cannot resume legacy YouTube playback; queue the link again with `/que` to match on Spotify or SoundCloud")
	}
	item := state.QueueItem{
		GuildID:      q.guildID,
		Source:       src,
		URL:          saved.ExtURL,
		Title:        saved.ExtTitle,
		Artist:       saved.ExtArtist,
		DurationMs:   saved.ExtDurationMs,
		ThumbnailURL: saved.ExtThumbnailURL,
	}
	if item.Title == "" {
		item.Title = item.URL
	}
	startPos := clampExternalPosition(saved.ExtPositionMs, item.DurationMs)

	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return fmt.Errorf("session is closed")
	}
	q.mu.Unlock()

	if saved.ExtPaused {
		q.mu.Lock()
		cp := item
		q.mode = modeQueueExternal
		q.currentItem = &cp
		q.externalHandle = nil
		q.externalPaused = true
		q.externalPausedMs = startPos
		q.externalGen++
		q.stopExtPosLoopLocked()
		q.mu.Unlock()

		q.setSpotifyAudioMuted(true)
		q.pauseSpotifyOnly()
		q.persistExternalState(ctx, &item, startPos, false, true)
		if bench := q.benchmarkHooks(); bench != nil {
			bench.OnExternalStart(item, startPos, true)
		}
		q.triggerPrewarm()
		q.log.Info("restored paused external track after restart",
			slog.String("source", item.Source),
			slog.String("title", item.Title),
			slog.Int64("position_ms", startPos),
		)
		return nil
	}

	if err := q.startExternalStreamLocked(ctx, item, startPos, extStartFresh, 0); err != nil {
		q.clearExternalPersistence(ctx)
		return err
	}
	q.log.Info("resumed external track after restart",
		slog.String("source", item.Source),
		slog.String("title", item.Title),
		slog.Int64("position_ms", startPos),
	)
	return nil
}

func (q *queueCoordinator) isSpotifyActivelyPlaying(ctx context.Context) bool {
	if q.spSess == nil || isAudioOnlySession(q.spSess) {
		return false
	}
	stCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	st, err := q.spSess.Status(stCtx)
	cancel()
	if err == nil && st != nil {
		if !st.Stopped && !st.Paused && st.Track != nil && st.Track.URI != "" {
			q.mu.Lock()
			q.lastSpotTrackURI = st.Track.URI
			q.lastSpotContext = st.ContextURI
			q.lastSpotPosMs = st.Track.PositionMs
			q.lastSpotDurMs = int64(st.Track.DurationMs)
			q.lastSpotPaused = false
			q.mu.Unlock()
			return true
		}
		return false
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lastSpotTrackURI != "" && !q.lastSpotPaused
}

// OnSpotifyPositionTick tracks live Spotify playback progress for end-of-track detection.
func (q *queueCoordinator) OnSpotifyPositionTick(tick spotify.PositionTick) {
	if tick.TrackURI == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	switch q.mode {
	case modeSpotifyContext:
		if tick.TrackURI == q.lastSpotTrackURI {
			q.lastSpotPosMs = tick.PositionMs
			if tick.DurationMs > 0 {
				q.lastSpotDurMs = int64(tick.DurationMs)
			}
			q.lastSpotPaused = tick.Paused
		}
	case modeQueueSpotify:
		if q.currentItem != nil && tick.TrackURI == q.currentItem.URL {
			if !tick.Paused && !tick.Loading {
				q.queueSpotObservedPlaying = true
			}
			if tick.PositionMs > q.queueSpotMaxPosMs {
				q.queueSpotMaxPosMs = tick.PositionMs
			}
			if tick.DurationMs > 0 {
				q.queueSpotDurMs = int64(tick.DurationMs)
			}
		}
	case modeQueueExternal:
		if !tick.Paused && !isAudioOnlySession(q.spSess) {
			q.bgWG.Add(1)
			go func() {
				defer q.bgWG.Done()
				q.enforceSpotifyPausedDuringExternal()
			}()
		}
	}
}

// OnSpotifyState observes Spotify state changes to hand off to the DB queue when a Spotify
// track finishes, and to advance when a DB-queued Spotify track finishes.
func (q *queueCoordinator) OnSpotifyState(st *spotify.Status) {
	if st == nil {
		return
	}
	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	mode := q.mode
	prevTrackURI := q.lastSpotTrackURI
	prevPaused := q.lastSpotPaused
	prevPosMs := q.lastSpotPosMs
	prevDurMs := q.lastSpotDurMs
	curItem := q.currentItem
	obsPlaying := q.queueSpotObservedPlaying
	maxPos := q.queueSpotMaxPosMs
	qDur := q.queueSpotDurMs
	startedAt := q.queueSpotStartedAt
	q.mu.Unlock()

	switch mode {
	case modeSpotifyContext:
		// Track volume changes from Spotify app too.
		if st.Connected && st.VolumeSteps > 0 {
			pct := int((st.Volume * 100) / st.VolumeSteps)
			q.mu.Lock()
			q.volume = pct
			q.mu.Unlock()
		}

		curURI := ""
		var curPos, curDur int64
		if st.Track != nil {
			curURI = st.Track.URI
			curPos = st.Track.PositionMs
			curDur = int64(st.Track.DurationMs)
		}

		hasQueued := false
		if q.store != nil {
			dbCtx, dbCancel := context.WithTimeout(q.ctx, 2*time.Second)
			cnt, err := q.store.QueueCount(dbCtx, q.guildID)
			dbCancel()
			hasQueued = err == nil && cnt > 0
		}

		if hasQueued && prevTrackURI != "" {
			// Case 1: Spotify automatically advanced from the finishing track to the next track in its context.
			if !st.Stopped && curURI != "" && curURI != prevTrackURI {
				snap := &spotifyResumeSnapshot{
					contextURI: st.ContextURI,
					trackURI:   curURI,
					positionMs: 0,
					wasPlaying: true,
				}
				q.mu.Lock()
				q.savedSpotify = snap
				q.lastSpotTrackURI = curURI
				q.lastSpotContext = st.ContextURI
				q.lastSpotPosMs = 0
				q.lastSpotDurMs = curDur
				q.lastSpotPaused = true
				q.mu.Unlock()

				q.pauseSpotifyBestEffort()
				if err := q.startNextFromQueueLocked(q.ctx); err != nil {
					q.log.Warn("failed handing off from Spotify to queued track", slog.Any("err", err))
				}
				return
			}

			// Case 2: Spotify reached end of a single track / end of playlist and stopped or paused at 0.
			endedAtTail := st.Stopped ||
				(st.Paused && !prevPaused && curURI == prevTrackURI && prevDurMs > 0 && prevPosMs >= prevDurMs-6000 && curPos <= 2000)
			if endedAtTail {
				q.mu.Lock()
				q.savedSpotify = nil
				q.lastSpotTrackURI = ""
				q.lastSpotPaused = true
				q.mu.Unlock()

				if err := q.startNextFromQueueLocked(q.ctx); err != nil {
					q.log.Warn("failed starting queued track after Spotify ended", slog.Any("err", err))
				}
				return
			}
		}

		// Normal Spotify state tracking.
		q.mu.Lock()
		if st.Stopped || curURI == "" {
			q.lastSpotTrackURI = ""
			q.lastSpotContext = ""
			q.lastSpotPosMs = 0
			q.lastSpotDurMs = 0
			q.lastSpotPaused = true
		} else {
			q.lastSpotTrackURI = curURI
			q.lastSpotContext = st.ContextURI
			q.lastSpotPosMs = curPos
			q.lastSpotDurMs = curDur
			q.lastSpotPaused = st.Paused
		}
		q.mu.Unlock()

	case modeQueueSpotify:
		if curItem == nil {
			return
		}
		curURI := ""
		var curPos, curDur int64
		if st.Track != nil {
			curURI = st.Track.URI
			curPos = st.Track.PositionMs
			curDur = int64(st.Track.DurationMs)
		}

		if curURI == curItem.URL {
			if !st.Paused && !st.Buffering {
				obsPlaying = true
			}
			if curPos > maxPos {
				maxPos = curPos
			}
			if curDur > 0 {
				qDur = curDur
			}
			q.mu.Lock()
			q.queueSpotObservedPlaying = obsPlaying
			q.queueSpotMaxPosMs = maxPos
			q.queueSpotDurMs = qDur
			q.mu.Unlock()

			// Single Spotify track finished and paused back at 0ms.
			nearEnd := qDur > 0 && (maxPos >= qDur-6000 || time.Since(startedAt) >= time.Duration(max(qDur-4000, 1000))*time.Millisecond)
			if obsPlaying && st.Paused && curPos <= 2000 && nearEnd {
				q.advanceAfterQueueItemLocked(q.ctx, true)
			}
			return
		}

		// Spotify stopped after finishing the queued track.
		if obsPlaying && (st.Stopped || curURI == "") {
			q.advanceAfterQueueItemLocked(q.ctx, true)
			return
		}

		// Spotify autoplay/radio jumped to a different track after the queued track ended.
		if obsPlaying && curURI != "" && curURI != curItem.URL {
			q.pauseSpotifyBestEffort()
			q.advanceAfterQueueItemLocked(q.ctx, true)
		}

	case modeQueueExternal:
		if isAudioOnlySession(q.spSess) {
			return
		}
		// Spotify Web Playback SDK can ignore a pause sent mid-track-load and auto-play once loaded.
		// Actively keep Chrome muted and re-issue pause whenever Spotify reports unpaused playback.
		if !st.Stopped {
			q.setSpotifyAudioMuted(true)
			if !st.Paused {
				q.mu.Lock()
				shouldPause := q.lastEnforcedPauseAt.IsZero() || time.Since(q.lastEnforcedPauseAt) >= 100*time.Millisecond
				if shouldPause {
					q.lastEnforcedPauseAt = time.Now()
				}
				q.mu.Unlock()
				if shouldPause {
					q.log.Info("Spotify remained unpaused during external playback; re-pausing Spotify")
					q.pauseSpotifyOnly()
				}
			}
		}
	}
}

// Skip handles /next across YouTube, SoundCloud, queued Spotify tracks, and Spotify context.
func (q *queueCoordinator) Skip(ctx context.Context) (string, error) {
	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return "", fmt.Errorf("session is closed")
	}
	mode := q.mode
	curItem := q.currentItem
	handle := q.externalHandle
	posMs := q.externalPositionLocked()
	q.mu.Unlock()

	switch mode {
	case modeQueueExternal:
		q.mu.Lock()
		q.externalHandle = nil
		q.externalPaused = false
		q.externalPausedMs = 0
		q.externalGen++
		q.stopExtPosLoopLocked()
		q.mu.Unlock()
		if handle != nil {
			handle.Stop()
		}
		if curItem != nil {
			if bench := q.benchmarkHooks(); bench != nil {
				bench.OnExternalEnd(curItem.URL, posMs, "skipped")
			}
		}
		q.resetPipelineBuffer()
		msg, err := q.advanceAfterQueueItemLocked(ctx, true)
		if err != nil {
			return "", err
		}
		if msg != "" {
			return "Skipped **" + formatItemTitle(curItem) + "**. " + msg, nil
		}
		return "Skipped **" + formatItemTitle(curItem) + "**.", nil

	case modeQueueSpotify:
		q.pauseSpotifyBestEffort()
		q.resetPipelineBuffer()
		msg, err := q.advanceAfterQueueItemLocked(ctx, true)
		if err != nil {
			return "", err
		}
		if msg != "" {
			return "Skipped **" + formatItemTitle(curItem) + "**. " + msg, nil
		}
		return "Skipped **" + formatItemTitle(curItem) + "**.", nil

	case modeSpotifyContext:
		// If DB queue has upcoming items, skip the current Spotify song and start the DB queue now.
		hasQueued := false
		if q.store != nil {
			cnt, err := q.store.QueueCount(ctx, q.guildID)
			hasQueued = err == nil && cnt > 0
		}
		if hasQueued {
			if !isAudioOnlySession(q.spSess) {
				q.captureCurrentSpotifyForSkipLocked(ctx)
				q.pauseSpotifyBestEffort()
			}
			q.resetPipelineBuffer()
			if err := q.startNextFromQueueLocked(ctx); err != nil {
				return "", err
			}
			q.mu.Lock()
			started := q.currentItem
			q.mu.Unlock()
			if started != nil {
				return fmt.Sprintf("Skipped to **%s** (%s).", formatItemTitle(started), media.Source(started.Source).Label()), nil
			}
			return "Skipped to the next queued song.", nil
		}

		if isAudioOnlySession(q.spSess) {
			return "", fmt.Errorf("nothing is currently playing and the queue is empty")
		}

		// Empty DB queue: delegate straight to Spotify Connect.
		if err := q.spSess.Next(ctx); err != nil {
			if errors.Is(err, spotify.ErrNotLinked) {
				return "", fmt.Errorf("nothing is currently playing and the queue is empty")
			}
			return "", err
		}
		return "Skipped to the next track.", nil
	}

	return "Skipped to the next track.", nil
}

// Previous handles /previous across YouTube/SoundCloud and Spotify.
func (q *queueCoordinator) Previous(ctx context.Context) (string, error) {
	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return "", fmt.Errorf("session is closed")
	}
	mode := q.mode
	curItem := q.currentItem
	handle := q.externalHandle
	posMs := q.externalPositionLocked()
	var prevItem *state.QueueItem
	if len(q.history) > 0 {
		cp := q.history[len(q.history)-1]
		prevItem = &cp
	}
	q.mu.Unlock()

	if mode == modeQueueExternal && curItem != nil {
		// Restart current external track if >3s in or no previous queue history; otherwise play previous item.
		target := *curItem
		restarted := true
		if posMs <= 3000 && prevItem != nil {
			target = *prevItem
			restarted = false
			q.mu.Lock()
			if len(q.history) > 0 {
				q.history = q.history[:len(q.history)-1]
			}
			q.mu.Unlock()
		}

		q.mu.Lock()
		q.externalHandle = nil
		q.externalPaused = false
		q.externalPausedMs = 0
		q.externalGen++
		q.stopExtPosLoopLocked()
		q.mu.Unlock()
		if handle != nil {
			handle.Stop()
		}
		if bench := q.benchmarkHooks(); bench != nil {
			bench.OnExternalEnd(curItem.URL, posMs, "skipped")
		}
		q.resetPipelineBuffer()
		if err := q.playQueueItemLocked(ctx, target); err != nil {
			return "", err
		}
		if restarted {
			return fmt.Sprintf("Restarted **%s**.", formatItemTitle(&target)), nil
		}
		return fmt.Sprintf("Returned to **%s** (%s).", formatItemTitle(&target), media.Source(target.Source).Label()), nil
	}

	if isAudioOnlySession(q.spSess) {
		if prevItem != nil {
			q.mu.Lock()
			if len(q.history) > 0 {
				q.history = q.history[:len(q.history)-1]
			}
			q.mu.Unlock()
			q.resetPipelineBuffer()
			if err := q.playQueueItemLocked(ctx, *prevItem); err != nil {
				return "", err
			}
			return fmt.Sprintf("Returned to **%s** (%s).", formatItemTitle(prevItem), media.Source(prevItem.Source).Label()), nil
		}
		return "", fmt.Errorf("no previous track available")
	}

	if err := q.spSess.Previous(ctx); err != nil {
		if errors.Is(err, spotify.ErrNotLinked) {
			return "", fmt.Errorf("no previous track available")
		}
		return "", err
	}
	return "Returned to the previous track.", nil
}

func (q *queueCoordinator) captureCurrentSpotifyForSkipLocked(ctx context.Context) {
	stCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	st, err := q.spSess.Status(stCtx)
	cancel()

	q.mu.Lock()
	defer q.mu.Unlock()

	if err == nil && st != nil && !st.Stopped && st.Track != nil && st.Track.URI != "" {
		if st.ContextURI != "" {
			q.savedSpotify = &spotifyResumeSnapshot{
				contextURI:  st.ContextURI,
				trackURI:    st.Track.URI,
				positionMs:  0,
				wasPlaying:  true,
				advanceNext: true,
			}
		} else {
			q.savedSpotify = nil
		}
		return
	}
	if q.lastSpotContext != "" && q.lastSpotTrackURI != "" {
		q.savedSpotify = &spotifyResumeSnapshot{
			contextURI:  q.lastSpotContext,
			trackURI:    q.lastSpotTrackURI,
			positionMs:  0,
			wasPlaying:  true,
			advanceNext: true,
		}
	}
}

func (q *queueCoordinator) startNextFromQueueLocked(ctx context.Context) error {
	if q.store == nil {
		return nil
	}
	var lastErr error
	for attempts := 0; attempts < 5; attempts++ {
		item, err := q.store.PopNextQueueItem(ctx, q.guildID)
		if err != nil {
			return err
		}
		if item == nil {
			_, resErr := q.resumeSavedSpotifyLocked(ctx)
			if lastErr != nil {
				return lastErr
			}
			return resErr
		}
		if err := q.playQueueItemLocked(ctx, *item); err != nil {
			lastErr = err
			q.log.Warn("failed starting queued item; skipping to next",
				slog.String("source", item.Source),
				slog.String("title", item.Title),
				slog.Any("err", err),
			)
			continue
		}
		q.mu.Lock()
		q.consecErrors = 0
		q.mu.Unlock()
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("failed starting queued tracks after multiple attempts")
}

func (q *queueCoordinator) resetQueueModeToIdleLocked(ctx context.Context) {
	q.setSpotifyAudioMuted(false)
	q.mu.Lock()
	q.mode = modeSpotifyContext
	q.currentItem = nil
	q.externalPaused = false
	q.externalPausedMs = 0
	q.consecErrors = 0
	q.mu.Unlock()
	q.clearExternalPersistence(ctx)
}

func (q *queueCoordinator) advanceAfterQueueItemLocked(ctx context.Context, recordHistory bool) (string, error) {
	q.mu.Lock()
	if recordHistory && q.currentItem != nil {
		q.history = append(q.history, *q.currentItem)
		if len(q.history) > 20 {
			q.history = q.history[len(q.history)-20:]
		}
	}
	q.currentItem = nil
	q.externalPaused = false
	q.externalPausedMs = 0
	q.mu.Unlock()

	if q.store != nil {
		item, err := q.store.PopNextQueueItem(ctx, q.guildID)
		if err != nil {
			q.resetQueueModeToIdleLocked(ctx)
			return "", err
		}
		if item != nil {
			if playErr := q.playQueueItemLocked(ctx, *item); playErr != nil {
				q.log.Warn("failed starting next queued item", slog.String("title", item.Title), slog.Any("err", playErr))
				q.mu.Lock()
				q.consecErrors++
				tooMany := q.consecErrors >= 3
				q.mu.Unlock()
				if !tooMany {
					return q.advanceAfterQueueItemLocked(ctx, false)
				}
				q.resetQueueModeToIdleLocked(ctx)
				return "", playErr
			}
			q.mu.Lock()
			q.consecErrors = 0
			q.mu.Unlock()
			return fmt.Sprintf("Now playing **%s** (%s).", formatItemTitle(item), media.Source(item.Source).Label()), nil
		}
	}

	resumed, err := q.resumeSavedSpotifyLocked(ctx)
	if err != nil {
		return "", err
	}
	if resumed {
		return "Queue finished — resuming Spotify.", nil
	}
	return "", nil
}

func (q *queueCoordinator) playQueueItemLocked(ctx context.Context, item state.QueueItem) error {
	switch media.Source(item.Source) {
	case media.SourceSpotify:
		if isAudioOnlySession(q.spSess) {
			return errors.New(errSpotifyAudioOnlyMsg)
		}
		sq, ok := q.spSess.(spotifyQueueSession)
		if !ok || sq == nil {
			return fmt.Errorf("Spotify session does not support unified queue playback")
		}
		q.clearExternalPersistence(ctx)

		q.mu.Lock()
		q.mode = modeQueueSpotify
		cp := item
		q.currentItem = &cp
		q.externalPaused = false
		q.externalPausedMs = 0
		q.stopExtPosLoopLocked()
		q.queueSpotObservedPlaying = false
		q.queueSpotMaxPosMs = 0
		q.queueSpotDurMs = item.DurationMs
		q.queueSpotStartedAt = time.Now()
		q.mu.Unlock()

		q.setSpotifyAudioMuted(false)
		sq.ResetAudioBuffer()
		playCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := sq.PlayTrackURI(playCtx, item.URL)
		cancel()
		if err != nil {
			q.mu.Lock()
			q.mode = modeSpotifyContext
			q.currentItem = nil
			q.mu.Unlock()
			return err
		}
		q.triggerPrewarm()
		q.notifyTrackPlay(cp)
		q.notifyChange()
		q.log.Info("started queued Spotify track", slog.String("title", item.Title), slog.String("uri", item.URL))
		return nil

	case media.SourceYouTube:
		if strings.TrimSpace(item.Title) == "" {
			return fmt.Errorf("legacy YouTube track %q has no title and cannot be matched on Spotify or SoundCloud", item.URL)
		}
		bridged, err := q.resolveYouTubeTrackToNonYouTube(ctx, media.ResolvedTrack{
			Source:     media.SourceYouTube,
			URL:        item.URL,
			Title:      item.Title,
			Artist:     item.Artist,
			DurationMs: item.DurationMs,
		}, item.RequestedBy)
		if err != nil {
			return fmt.Errorf("cannot match legacy YouTube track %q on Spotify or SoundCloud: %w", item.Title, err)
		}
		return q.playQueueItemLocked(ctx, *bridged)

	case media.SourceSoundCloud:
		return q.startExternalStreamLocked(ctx, item, 0, extStartFresh, 0)

	default:
		return fmt.Errorf("unsupported queued track source %q", item.Source)
	}
}

func (q *queueCoordinator) startExternalStreamLocked(
	ctx context.Context,
	item state.QueueItem,
	startPosMs int64,
	kind extStartKind,
	prevPosMs int64,
) error {
	if media.Source(item.Source) == media.SourceYouTube {
		return fmt.Errorf("direct YouTube audio streaming is disabled")
	}
	if q.player == nil {
		return fmt.Errorf("external audio player is unavailable")
	}
	sq, ok := q.spSess.(spotifyQueueSession)
	if !ok || sq == nil || sq.PulseSinkName() == "" {
		return fmt.Errorf("audio sink unavailable for SoundCloud playback")
	}
	sinkName := sq.PulseSinkName()
	startPosMs = clampExternalPosition(startPosMs, item.DurationMs)
	streamURL, headers, _ := q.lookupCachedStream(item.URL)

	q.mu.Lock()
	q.mode = modeQueueExternal
	cp := item
	q.currentItem = &cp
	q.externalPaused = false
	q.externalPausedMs = startPosMs
	q.externalGen++
	gen := q.externalGen
	vol := q.volume
	q.lastEnforcedPauseAt = time.Time{}
	q.stopExtPosLoopLocked()
	q.mu.Unlock()

	// Mute Chrome's PulseAudio sink-input immediately and pause Spotify so both can never overlap.
	q.setSpotifyAudioMuted(true)
	q.pauseSpotifyOnly()
	sq.ResetAudioBuffer()

	opts := media.StartOptions{
		Source:            media.Source(item.Source),
		GuildID:           q.guildID,
		SinkName:          sinkName,
		TrackURL:          item.URL,
		StreamURL:         streamURL,
		HTTPHeaders:       headers,
		StartPosMs:        startPosMs,
		InitialVolume:     vol,
		NormalizeLoudness: true,
		OnDuration: func(durMs int64) {
			if durMs <= 0 {
				return
			}
			q.mu.Lock()
			updated := false
			if !q.closed && q.externalGen == gen && q.currentItem != nil && q.currentItem.DurationMs == 0 {
				q.currentItem.DurationMs = durMs
				updated = true
			}
			q.mu.Unlock()
			if updated {
				q.notifyChange()
			}
		},
	}
	handle, err := q.player.StartWithOptions(q.ctx, opts, func(naturalEOF bool, playErr error) {
		go q.onExternalTrackFinished(gen, item, naturalEOF, playErr)
	})
	if err != nil {
		if kind == extStartResume {
			q.mu.Lock()
			if q.externalGen == gen {
				q.externalPaused = true
				q.externalPausedMs = startPosMs
			}
			q.mu.Unlock()
			return err
		}
		q.setSpotifyAudioMuted(false)
		q.mu.Lock()
		if q.externalGen == gen {
			q.mode = modeSpotifyContext
			q.currentItem = nil
			q.externalPaused = false
			q.externalPausedMs = 0
		}
		q.mu.Unlock()
		q.clearExternalPersistence(ctx)
		if kind == extStartSeek {
			if bench := q.benchmarkHooks(); bench != nil {
				bench.OnExternalEnd(item.URL, prevPosMs, "error")
			}
		}
		return err
	}

	q.mu.Lock()
	if q.closed || q.externalGen != gen {
		q.mu.Unlock()
		handle.Stop()
		return nil
	}
	q.externalHandle = handle
	q.startExtPosLoopLocked(gen)
	shouldVerifySpotify := !isAudioOnlySession(q.spSess)
	if shouldVerifySpotify {
		q.bgWG.Add(1)
	}
	q.mu.Unlock()

	q.persistExternalState(ctx, &cp, startPosMs, true, false)
	if kind == extStartFresh {
		q.notifyTrackPlay(cp)
	}

	if bench := q.benchmarkHooks(); bench != nil {
		switch kind {
		case extStartResume:
			bench.OnExternalResume(cp.URL, startPosMs)
		case extStartSeek:
			bench.OnExternalSeek(cp.URL, prevPosMs, startPosMs, true)
		default:
			bench.OnExternalStart(cp, startPosMs, false)
		}
	}

	// Re-verify Spotify stays paused & muted shortly after track load settles.
	if shouldVerifySpotify {
		go func() {
			defer q.bgWG.Done()
			timer := time.NewTimer(400 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-q.ctx.Done():
				return
			case <-timer.C:
			}
			q.mu.Lock()
			stillActive := !q.closed && q.mode == modeQueueExternal && q.externalGen == gen
			q.mu.Unlock()
			if stillActive {
				q.enforceSpotifyPausedDuringExternal()
			}
		}()
	}

	// Pre-warm the next queued YT/SC track asynchronously so handoffs start instantly.
	q.triggerPrewarm()
	q.notifyChange()

	q.log.Info("started queued external track",
		slog.String("source", item.Source),
		slog.String("title", item.Title),
		slog.String("url", item.URL),
		slog.Int64("start_pos_ms", startPosMs),
		slog.Bool("cached_stream", streamURL != ""),
	)
	return nil
}

func (q *queueCoordinator) onExternalTrackFinished(gen uint64, item state.QueueItem, naturalEOF bool, playErr error) {
	q.mu.Lock()
	if q.closed || q.externalGen != gen || q.mode != modeQueueExternal {
		q.mu.Unlock()
		return
	}
	var eofPosMs int64
	if q.externalHandle != nil {
		if livePos := q.handlePositionMs(q.externalHandle); livePos > 0 {
			eofPosMs = livePos
		} else {
			eofPosMs = q.externalPausedMs
		}
	} else {
		eofPosMs = q.externalPausedMs
	}
	bench := q.bench
	q.mu.Unlock()

	if naturalEOF && playErr == nil && bench != nil {
		bench.OnExternalDraining(item.URL, eofPosMs)
	}

	if naturalEOF && playErr == nil && q.tailDrainWait > 0 {
		// Allow the 1-second audio pipeline prebuffer tail of the finishing YT/SC song to play out completely.
		timer := time.NewTimer(q.tailDrainWait)
		select {
		case <-q.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed || q.externalGen != gen || q.mode != modeQueueExternal {
		q.mu.Unlock()
		return
	}
	q.externalHandle = nil
	q.externalPaused = false
	q.externalPausedMs = 0
	q.stopExtPosLoopLocked()
	if !naturalEOF && playErr != nil {
		q.consecErrors++
	} else {
		q.consecErrors = 0
	}
	tooMany := q.consecErrors >= 3
	bench = q.bench
	q.mu.Unlock()

	endReason := "completed"
	if playErr != nil {
		endReason = "error"
		if !naturalEOF {
			q.invalidateCachedStream(item.URL)
		}
	} else if !naturalEOF {
		endReason = "stopped"
	}
	if bench != nil {
		bench.OnExternalEnd(item.URL, eofPosMs, endReason)
	}

	if playErr != nil {
		q.log.Warn("external track playback ended with error",
			slog.String("source", item.Source),
			slog.String("title", item.Title),
			slog.Any("err", playErr),
		)
		if tooMany {
			q.mu.Lock()
			q.mode = modeSpotifyContext
			q.currentItem = nil
			q.mu.Unlock()
			q.clearExternalPersistence(q.ctx)
			_, _ = q.resumeSavedSpotifyLocked(q.ctx)
			return
		}
	} else {
		q.log.Info("external track completed",
			slog.String("source", item.Source),
			slog.String("title", item.Title),
		)
	}

	if _, err := q.advanceAfterQueueItemLocked(q.ctx, naturalEOF); err != nil {
		q.log.Warn("failed advancing queue after external track ended", slog.Any("err", err))
	}
}

func (q *queueCoordinator) resumeSavedSpotifyLocked(ctx context.Context) (bool, error) {
	q.mu.Lock()
	snap := q.savedSpotify
	q.savedSpotify = nil
	q.mode = modeSpotifyContext
	q.currentItem = nil
	q.externalPaused = false
	q.externalPausedMs = 0
	q.stopExtPosLoopLocked()
	q.mu.Unlock()

	q.clearExternalPersistence(ctx)
	q.setSpotifyAudioMuted(false)

	if isAudioOnlySession(q.spSess) || snap == nil || !snap.wasPlaying || (snap.contextURI == "" && snap.trackURI == "") {
		q.resetPipelineBufferForStop()
		q.notifyChange()
		return false, nil
	}

	q.resetPipelineBuffer()
	resumeCtx, cancel := context.WithTimeout(ctx, spotifyResumeTimeout)
	err := q.spSess.ResumePlayback(resumeCtx, snap.contextURI, snap.trackURI, snap.positionMs)
	cancel()
	if err != nil {
		q.log.Warn("failed resuming Spotify after DB queue finished", slog.Any("err", err))
		return false, err
	}
	if snap.advanceNext {
		nextCtx, nextCancel := context.WithTimeout(ctx, spotifyCallTimeout)
		_ = q.spSess.Next(nextCtx)
		nextCancel()
	}
	q.log.Info("resumed Spotify playback after queue finished",
		slog.String("context_uri", snap.contextURI),
		slog.String("track_uri", snap.trackURI),
		slog.Int64("position_ms", snap.positionMs),
		slog.Bool("advance_next", snap.advanceNext),
	)
	q.notifyChange()
	return true, nil
}

// --- Stream URL cache & background pre-warming ---

func (q *queueCoordinator) cacheStream(trackURL, streamURL string, headers map[string]string, resolvedAt time.Time) {
	trackURL = strings.TrimSpace(trackURL)
	streamURL = strings.TrimSpace(streamURL)
	if trackURL == "" || streamURL == "" {
		return
	}
	if resolvedAt.IsZero() {
		resolvedAt = time.Now()
	}
	var hdrCopy map[string]string
	if len(headers) > 0 {
		hdrCopy = maps.Clone(headers)
	}

	ttl := q.streamCacheTTL
	if ttl <= 0 {
		ttl = defaultStreamCacheTTL
	}
	now := time.Now()

	q.streamCacheMu.Lock()
	defer q.streamCacheMu.Unlock()
	if q.streamCache == nil {
		q.streamCache = make(map[string]cachedStreamEntry)
	}
	for k, v := range q.streamCache {
		if now.Sub(v.resolvedAt) >= ttl {
			delete(q.streamCache, k)
		}
	}
	if len(q.streamCache) >= streamCacheMaxEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range q.streamCache {
			if oldestKey == "" || v.resolvedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.resolvedAt
			}
		}
		if oldestKey != "" {
			delete(q.streamCache, oldestKey)
		}
	}
	q.streamCache[trackURL] = cachedStreamEntry{
		streamURL:   streamURL,
		httpHeaders: hdrCopy,
		resolvedAt:  resolvedAt,
	}
}

func (q *queueCoordinator) lookupCachedStream(trackURL string) (string, map[string]string, bool) {
	trackURL = strings.TrimSpace(trackURL)
	if trackURL == "" {
		return "", nil, false
	}
	ttl := q.streamCacheTTL
	if ttl <= 0 {
		ttl = defaultStreamCacheTTL
	}

	q.streamCacheMu.Lock()
	defer q.streamCacheMu.Unlock()
	entry, ok := q.streamCache[trackURL]
	if !ok {
		return "", nil, false
	}
	if time.Since(entry.resolvedAt) >= ttl {
		delete(q.streamCache, trackURL)
		return "", nil, false
	}
	var hdrCopy map[string]string
	if len(entry.httpHeaders) > 0 {
		hdrCopy = maps.Clone(entry.httpHeaders)
	}
	return entry.streamURL, hdrCopy, true
}

func (q *queueCoordinator) invalidateCachedStream(trackURL string) {
	trackURL = strings.TrimSpace(trackURL)
	if trackURL == "" {
		return
	}
	q.streamCacheMu.Lock()
	delete(q.streamCache, trackURL)
	q.streamCacheMu.Unlock()
}

func (q *queueCoordinator) cancelPrewarm() {
	q.prewarmMu.Lock()
	cancel := q.prewarmCancel
	q.prewarmCancel = nil
	q.prewarmURL = ""
	q.prewarmMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (q *queueCoordinator) triggerPrewarm() {
	if q.resolver == nil || q.store == nil {
		return
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.bgWG.Add(1)
	q.mu.Unlock()

	go func() {
		defer q.bgWG.Done()
		q.runPrewarm()
	}()
}

func (q *queueCoordinator) runPrewarm() {
	listCtx, listCancel := context.WithTimeout(q.ctx, 2*time.Second)
	upcoming, err := q.store.ListQueue(listCtx, q.guildID)
	listCancel()
	if err != nil || len(upcoming) == 0 {
		return
	}

	nextItem := upcoming[0]
	src := media.Source(nextItem.Source)
	if src != media.SourceSoundCloud {
		return
	}
	targetURL := strings.TrimSpace(nextItem.URL)
	if targetURL == "" {
		return
	}
	if _, _, ok := q.lookupCachedStream(targetURL); ok {
		return
	}

	q.prewarmMu.Lock()
	if q.prewarmURL == targetURL && q.prewarmCancel != nil {
		q.prewarmMu.Unlock()
		return
	}
	prevCancel := q.prewarmCancel
	pwCtx, pwCancel := context.WithTimeout(q.ctx, prewarmResolveTimeout)
	q.prewarmCancel = pwCancel
	q.prewarmURL = targetURL
	q.prewarmMu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}
	defer func() {
		pwCancel()
		q.prewarmMu.Lock()
		if q.prewarmURL == targetURL {
			q.prewarmCancel = nil
			q.prewarmURL = ""
		}
		q.prewarmMu.Unlock()
	}()

	streamURL, headers, err := q.resolver.ResolveStream(pwCtx, targetURL)
	if err != nil {
		if pwCtx.Err() == nil {
			q.log.Debug("background stream pre-warm failed", slog.String("url", targetURL), slog.Any("err", err))
		}
		return
	}
	if streamURL != "" {
		q.cacheStream(targetURL, streamURL, headers, time.Now())
		q.log.Debug("pre-warmed direct stream URL for next queued track",
			slog.String("title", nextItem.Title),
			slog.String("url", targetURL),
		)
	}
}

// --- External playback persistence ---

func (q *queueCoordinator) persistExternalState(ctx context.Context, item *state.QueueItem, posMs int64, wasPlaying, paused bool) {
	if q.store == nil {
		return
	}
	parent := ctx
	if parent == nil || parent.Err() != nil {
		parent = context.Background()
	}
	dbCtx, cancel := context.WithTimeout(parent, extStatePersistTimeout)
	err := q.store.UpdateExternalPlayback(dbCtx, q.guildID, item, posMs, wasPlaying, paused)
	cancel()
	if err != nil {
		q.log.Warn("failed persisting external playback state", slog.Any("err", err))
	}
}

func (q *queueCoordinator) clearExternalPersistence(ctx context.Context) {
	q.persistExternalState(ctx, nil, 0, false, false)
}

// startExtPosLoopLocked starts periodic ~5s external position persistence while playing.
// Caller must hold q.mu.
func (q *queueCoordinator) startExtPosLoopLocked(gen uint64) {
	q.stopExtPosLoopLocked()
	if q.closed {
		return
	}
	interval := q.extPosInterval
	if interval <= 0 {
		interval = defaultExtPosInterval
	}
	loopCtx, loopCancel := context.WithCancel(q.ctx)
	q.externalPosStop = loopCancel
	q.bgWG.Add(1)

	go func() {
		defer q.bgWG.Done()
		defer loopCancel()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				q.mu.Lock()
				active := !q.closed && q.mode == modeQueueExternal && q.externalGen == gen &&
					!q.externalPaused && q.externalHandle != nil && q.currentItem != nil
				var posMs int64
				var curURL string
				var bench externalBenchmarkHooks
				if active {
					posMs = q.externalPositionLocked()
					curURL = q.currentItem.URL
					bench = q.bench
				}
				q.mu.Unlock()
				if !active {
					return
				}
				if q.store != nil {
					dbCtx, dbCancel := context.WithTimeout(loopCtx, extStatePersistTimeout)
					if err := q.store.UpdateExternalPosition(dbCtx, q.guildID, posMs); err != nil && loopCtx.Err() == nil {
						q.log.Warn("failed updating persisted external playback position", slog.Any("err", err))
					}
					dbCancel()
				}
				if bench != nil && curURL != "" {
					bench.OnExternalProgress(curURL, posMs)
				}
			}
		}
	}()
}

// stopExtPosLoopLocked stops any running periodic external position persistence loop.
// Caller must hold q.mu.
func (q *queueCoordinator) stopExtPosLoopLocked() {
	if q.externalPosStop != nil {
		q.externalPosStop()
		q.externalPosStop = nil
	}
}

// --- Spotify pause/mute & pipeline helpers ---

func (q *queueCoordinator) pauseSpotifyBestEffort() {
	q.pauseSpotifyOnly()
}

func (q *queueCoordinator) pauseSpotifyOnly() {
	if q.spSess == nil || isAudioOnlySession(q.spSess) {
		return
	}
	ctx, cancel := context.WithTimeout(q.ctx, 3*time.Second)
	defer cancel()
	if spm, ok := q.spSess.(spotifyPauseMuteSession); ok && spm != nil {
		_ = spm.PauseSpotifyOnly(ctx)
		return
	}
	_ = q.spSess.Pause(ctx)
}

func (q *queueCoordinator) setSpotifyAudioMuted(muted bool) {
	if q.spSess == nil || isAudioOnlySession(q.spSess) {
		return
	}
	if spm, ok := q.spSess.(spotifyPauseMuteSession); ok && spm != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = spm.SetSpotifyAudioMuted(ctx, muted)
		cancel()
	}
}

func (q *queueCoordinator) enforceSpotifyPausedDuringExternal() {
	if isAudioOnlySession(q.spSess) {
		return
	}
	q.transitionMu.Lock()
	defer q.transitionMu.Unlock()

	q.mu.Lock()
	if q.closed || q.mode != modeQueueExternal {
		q.mu.Unlock()
		return
	}
	if time.Since(q.lastEnforcedPauseAt) < 250*time.Millisecond {
		q.mu.Unlock()
		return
	}
	q.lastEnforcedPauseAt = time.Now()
	q.mu.Unlock()

	q.setSpotifyAudioMuted(true)
	q.pauseSpotifyOnly()
}

func (q *queueCoordinator) resetPipelineBuffer() {
	if sq, ok := q.spSess.(spotifyQueueSession); ok && sq != nil {
		sq.ResetAudioBuffer()
	}
}

func (q *queueCoordinator) resetPipelineBufferForStop() {
	if sq, ok := q.spSess.(spotifyQueueSession); ok && sq != nil {
		sq.ResetAudioBufferForStop()
	}
}

func clampExternalPosition(posMs, durationMs int64) int64 {
	if posMs < 0 {
		posMs = 0
	}
	if durationMs > 0 && posMs > durationMs {
		posMs = durationMs
	}
	return posMs
}

func formatItemTitle(item *state.QueueItem) string {
	if item == nil {
		return "Unknown Track"
	}
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = item.URL
	}
	if artist := strings.TrimSpace(item.Artist); artist != "" {
		return fmt.Sprintf("%s — %s", title, artist)
	}
	return title
}
