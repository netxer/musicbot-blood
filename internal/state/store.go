package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS active_sessions (
	guild_id          TEXT PRIMARY KEY,
	channel_id        TEXT NOT NULL,
	owner_user_id     TEXT NOT NULL,
	volume            INTEGER NOT NULL DEFAULT 80,
	context_uri       TEXT NOT NULL DEFAULT '',
	track_uri         TEXT NOT NULL DEFAULT '',
	position_ms       INTEGER NOT NULL DEFAULT 0,
	was_playing       INTEGER NOT NULL DEFAULT 0,
	audio_only        INTEGER NOT NULL DEFAULT 0,
	ext_source        TEXT NOT NULL DEFAULT '',
	ext_url           TEXT NOT NULL DEFAULT '',
	ext_title         TEXT NOT NULL DEFAULT '',
	ext_artist        TEXT NOT NULL DEFAULT '',
	ext_duration_ms   INTEGER NOT NULL DEFAULT 0,
	ext_thumbnail_url TEXT NOT NULL DEFAULT '',
	ext_position_ms   INTEGER NOT NULL DEFAULT 0,
	ext_was_playing   INTEGER NOT NULL DEFAULT 0,
	ext_paused        INTEGER NOT NULL DEFAULT 0,
	updated_at        INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS song_benchmarks (
	id                   INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id             TEXT NOT NULL,
	track_uri            TEXT NOT NULL DEFAULT '',
	track_name           TEXT NOT NULL DEFAULT '',
	artists              TEXT NOT NULL DEFAULT '',
	expected_duration_ms INTEGER NOT NULL DEFAULT 0,
	played_spotify_ms    INTEGER NOT NULL DEFAULT 0,
	actual_wall_ms       INTEGER NOT NULL DEFAULT 0,
	drift_ms             INTEGER NOT NULL DEFAULT 0,
	speed_ratio          REAL NOT NULL DEFAULT 1.0,
	frames_encoded       INTEGER NOT NULL DEFAULT 0,
	frames_sent          INTEGER NOT NULL DEFAULT 0,
	frames_dropped       INTEGER NOT NULL DEFAULT 0,
	underruns            INTEGER NOT NULL DEFAULT 0,
	underrun_skips       INTEGER NOT NULL DEFAULT 0,
	max_read_gap_ms      INTEGER NOT NULL DEFAULT 0,
	min_send_gap_ms      INTEGER NOT NULL DEFAULT 0,
	max_send_gap_ms      INTEGER NOT NULL DEFAULT 0,
	min_queue_depth      INTEGER NOT NULL DEFAULT 0,
	max_queue_depth      INTEGER NOT NULL DEFAULT 0,
	avg_cpu_pct          REAL NOT NULL DEFAULT 0,
	peak_cpu_pct         REAL NOT NULL DEFAULT 0,
	cpu_throttled_ms     INTEGER NOT NULL DEFAULT 0,
	pause_count          INTEGER NOT NULL DEFAULT 0,
	seek_count           INTEGER NOT NULL DEFAULT 0,
	end_reason           TEXT NOT NULL DEFAULT '',
	anomaly              TEXT NOT NULL DEFAULT '',
	started_at           INTEGER NOT NULL,
	ended_at             INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_song_benchmarks_guild_ended
ON song_benchmarks (guild_id, ended_at DESC);

CREATE TABLE IF NOT EXISTS play_queue (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id      TEXT NOT NULL,
	source        TEXT NOT NULL,
	url           TEXT NOT NULL,
	title         TEXT NOT NULL DEFAULT '',
	artist        TEXT NOT NULL DEFAULT '',
	duration_ms   INTEGER NOT NULL DEFAULT 0,
	thumbnail_url TEXT NOT NULL DEFAULT '',
	requested_by  TEXT NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	sort_order    INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_play_queue_guild_id
ON play_queue (guild_id, id ASC);

CREATE TABLE IF NOT EXISTS last_playback (
	guild_id          TEXT PRIMARY KEY,
	owner_user_id     TEXT NOT NULL DEFAULT '',
	volume            INTEGER NOT NULL DEFAULT 80,
	audio_only        INTEGER NOT NULL DEFAULT 0,
	context_uri       TEXT NOT NULL DEFAULT '',
	track_uri         TEXT NOT NULL DEFAULT '',
	track_title       TEXT NOT NULL DEFAULT '',
	track_artist      TEXT NOT NULL DEFAULT '',
	position_ms       INTEGER NOT NULL DEFAULT 0,
	ext_source        TEXT NOT NULL DEFAULT '',
	ext_url           TEXT NOT NULL DEFAULT '',
	ext_title         TEXT NOT NULL DEFAULT '',
	ext_artist        TEXT NOT NULL DEFAULT '',
	ext_duration_ms   INTEGER NOT NULL DEFAULT 0,
	ext_thumbnail_url TEXT NOT NULL DEFAULT '',
	ext_position_ms   INTEGER NOT NULL DEFAULT 0,
	left_at           INTEGER NOT NULL,
	expires_at        INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_last_playback_expires
ON last_playback (expires_at ASC);

CREATE TABLE IF NOT EXISTS play_history (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id     TEXT NOT NULL,
	source       TEXT NOT NULL DEFAULT '',
	url          TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	artist       TEXT NOT NULL DEFAULT '',
	duration_ms  INTEGER NOT NULL DEFAULT 0,
	requested_by TEXT NOT NULL DEFAULT '',
	played_at    INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_play_history_guild_played
ON play_history (guild_id, played_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS bot_metrics (
	key   TEXT PRIMARY KEY,
	value INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS youtube_cookies (
	discord_user_id TEXT PRIMARY KEY,
	account_label   TEXT NOT NULL DEFAULT '',
	cookies_json    TEXT NOT NULL,
	updated_at      INTEGER NOT NULL
);`

var addColumnMigrations = []string{
	`ALTER TABLE active_sessions ADD COLUMN audio_only INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE active_sessions ADD COLUMN ext_source TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE active_sessions ADD COLUMN ext_url TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE active_sessions ADD COLUMN ext_title TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE active_sessions ADD COLUMN ext_artist TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE active_sessions ADD COLUMN ext_duration_ms INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE active_sessions ADD COLUMN ext_thumbnail_url TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE active_sessions ADD COLUMN ext_position_ms INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE active_sessions ADD COLUMN ext_was_playing INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE active_sessions ADD COLUMN ext_paused INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE play_queue ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0;`,
}

var postMigrationStmts = []string{
	`UPDATE play_queue SET sort_order = id * 1000 WHERE sort_order = 0;`,
	`CREATE INDEX IF NOT EXISTS idx_play_queue_guild_sort ON play_queue (guild_id, sort_order ASC, id ASC);`,
}

// QueueItem represents one track waiting in a server's unified playback queue (Spotify, YouTube, or SoundCloud).
type QueueItem struct {
	ID           int64
	GuildID      string
	Source       string // "spotify", "youtube", "soundcloud"
	URL          string // canonical URL or Spotify URI
	Title        string
	Artist       string
	DurationMs   int64
	ThumbnailURL string
	RequestedBy  string // Discord user ID
	CreatedAt    time.Time
}

// SongBenchmark captures per-track playback duration, audio pipeline jitter, and CPU telemetry.
type SongBenchmark struct {
	ID                 int64
	GuildID            string
	TrackURI           string
	TrackName          string
	Artists            string
	ExpectedDurationMs int64
	PlayedSpotifyMs    int64
	ActualWallMs       int64
	DriftMs            int64
	SpeedRatio         float64
	FramesEncoded      int64
	FramesSent         int64
	FramesDropped      int64
	Underruns          int64
	UnderrunSkips      int64
	MaxReadGapMs       int64
	MinSendGapMs       int64
	MaxSendGapMs       int64
	MinQueueDepth      int
	MaxQueueDepth      int
	AvgCPUPct          float64
	PeakCPUPct         float64
	CPUThrottledMs     int64
	PauseCount         int
	SeekCount          int
	EndReason          string
	Anomaly            string
	StartedAt          time.Time
	EndedAt            time.Time
}

// SavedSession represents one server's persisted voice channel and playback state.
type SavedSession struct {
	GuildID         string
	ChannelID       string
	OwnerUserID     string
	Volume          int
	ContextURI      string
	TrackURI        string
	PositionMs      int64
	WasPlaying      bool
	AudioOnly       bool
	ExtSource       string
	ExtURL          string
	ExtTitle        string
	ExtArtist       string
	ExtDurationMs   int64
	ExtThumbnailURL string
	ExtPositionMs   int64
	ExtWasPlaying   bool
	ExtPaused       bool
	UpdatedAt       time.Time
}

// LastPlaybackTTL is how long the bot remembers the last track played before leaving for /rejoin.
const LastPlaybackTTL = 24 * time.Hour

// LastPlayback records the last active track/position when the bot left a guild's voice channel,
// retained for 24 hours so /rejoin can resume where playback left off.
type LastPlayback struct {
	GuildID         string
	OwnerUserID     string
	Volume          int
	AudioOnly       bool
	ContextURI      string
	TrackURI        string
	TrackTitle      string
	TrackArtist     string
	PositionMs      int64
	ExtSource       string
	ExtURL          string
	ExtTitle        string
	ExtArtist       string
	ExtDurationMs   int64
	ExtThumbnailURL string
	ExtPositionMs   int64
	LeftAt          time.Time
	ExpiresAt       time.Time
}

// HasTrack reports whether this snapshot contains a resumable Spotify or YouTube/SoundCloud track.
func (l LastPlayback) HasTrack() bool {
	return l.ExtURL != "" || l.TrackURI != "" || l.ContextURI != ""
}

// MaxPlayHistoryPerGuild caps how many played track records are kept per server.
const MaxPlayHistoryPerGuild = 200

// PlayHistoryItem represents one track that played in a server (Spotify, YouTube, or SoundCloud).
type PlayHistoryItem struct {
	ID          int64
	GuildID     string
	Source      string // "spotify", "youtube", "soundcloud"
	URL         string // canonical web URL or URI
	Title       string
	Artist      string
	DurationMs  int64
	RequestedBy string // Discord user ID if queued via /que
	PlayedAt    time.Time
}

const lastPlaybackColumns = `guild_id, owner_user_id, volume, audio_only, context_uri, track_uri, track_title, track_artist, position_ms,
	ext_source, ext_url, ext_title, ext_artist, ext_duration_ms, ext_thumbnail_url, ext_position_ms, left_at, expires_at`

const savedSessionColumns = `guild_id, channel_id, owner_user_id, volume, context_uri, track_uri, position_ms, was_playing,
	audio_only, ext_source, ext_url, ext_title, ext_artist, ext_duration_ms, ext_thumbnail_url, ext_position_ms, ext_was_playing, ext_paused,
	updated_at`

// Store persists active Discord voice + Spotify sessions in SQLite.
type Store struct {
	db *sql.DB
}

// Open opens (or initializes) a SQLite session store at dbPath.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create sqlite state directory: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, stmt := range []string{
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		schemaSQL,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("init sqlite %q: %w", dbPath, err)
		}
	}

	for _, stmt := range addColumnMigrations {
		if _, err := db.ExecContext(ctx, stmt); err != nil && !isDuplicateColumnErr(err) {
			_ = db.Close()
			return nil, fmt.Errorf("migrate sqlite %q (%s): %w", dbPath, stmt, err)
		}
	}

	for _, stmt := range postMigrationStmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("post-migrate sqlite %q (%s): %w", dbPath, stmt, err)
		}
	}

	st := &Store{db: db}
	if _, err := db.ExecContext(ctx, `
		INSERT OR IGNORE INTO bot_metrics (key, value)
		VALUES ('songs_played', MAX((SELECT COUNT(*) FROM song_benchmarks), (SELECT COUNT(*) FROM play_history)));
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("seed bot_metrics %q: %w", dbPath, err)
	}
	_, _ = st.PruneExpiredLastPlayback(ctx, time.Now().UTC())
	return st, nil
}

func isDuplicateColumnErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "duplicate column name")
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// UpsertSession inserts or updates a server's active voice and playback state.
func (s *Store) UpsertSession(ctx context.Context, sess SavedSession) error {
	updatedAt := sess.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}

	const q = `
INSERT INTO active_sessions (
	` + savedSessionColumns + `
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(guild_id) DO UPDATE SET
	channel_id        = excluded.channel_id,
	owner_user_id     = excluded.owner_user_id,
	volume            = excluded.volume,
	context_uri       = excluded.context_uri,
	track_uri         = excluded.track_uri,
	position_ms       = excluded.position_ms,
	was_playing       = excluded.was_playing,
	audio_only        = excluded.audio_only,
	ext_source        = excluded.ext_source,
	ext_url           = excluded.ext_url,
	ext_title         = excluded.ext_title,
	ext_artist        = excluded.ext_artist,
	ext_duration_ms   = excluded.ext_duration_ms,
	ext_thumbnail_url = excluded.ext_thumbnail_url,
	ext_position_ms   = excluded.ext_position_ms,
	ext_was_playing   = excluded.ext_was_playing,
	ext_paused        = excluded.ext_paused,
	updated_at        = excluded.updated_at;`

	_, err := s.db.ExecContext(
		ctx,
		q,
		sess.GuildID,
		sess.ChannelID,
		sess.OwnerUserID,
		sess.Volume,
		sess.ContextURI,
		sess.TrackURI,
		sess.PositionMs,
		boolToInt(sess.WasPlaying),
		boolToInt(sess.AudioOnly),
		sess.ExtSource,
		sess.ExtURL,
		sess.ExtTitle,
		sess.ExtArtist,
		sess.ExtDurationMs,
		sess.ExtThumbnailURL,
		sess.ExtPositionMs,
		boolToInt(sess.ExtWasPlaying),
		boolToInt(sess.ExtPaused),
		updatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("upsert session %s: %w", sess.GuildID, err)
	}
	return nil
}

// GetSession returns the persisted session for guildID, or (nil, nil) if none exists.
func (s *Store) GetSession(ctx context.Context, guildID string) (*SavedSession, error) {
	const q = `
SELECT ` + savedSessionColumns + `
FROM active_sessions
WHERE guild_id = ?;`

	row := s.db.QueryRowContext(ctx, q, guildID)
	sess, err := scanSavedSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get session %s: %w", guildID, err)
	}
	return &sess, nil
}

// ListSessions returns all persisted server sessions ordered newest-first.
func (s *Store) ListSessions(ctx context.Context) ([]SavedSession, error) {
	const q = `
SELECT ` + savedSessionColumns + `
FROM active_sessions
ORDER BY updated_at DESC;`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	var out []SavedSession
	for rows.Next() {
		sess, err := scanSavedSession(rows)
		if err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return out, nil
}

// UpdateChannel updates the persisted Discord voice channel ID for guildID.
func (s *Store) UpdateChannel(ctx context.Context, guildID, channelID string) error {
	const q = `UPDATE active_sessions SET channel_id = ?, updated_at = ? WHERE guild_id = ?;`
	if _, err := s.db.ExecContext(ctx, q, channelID, time.Now().Unix(), guildID); err != nil {
		return fmt.Errorf("update channel %s: %w", guildID, err)
	}
	return nil
}

// UpdatePlayback updates Spotify playback metadata and volume for an active guild session.
func (s *Store) UpdatePlayback(
	ctx context.Context,
	guildID string,
	volume int,
	contextURI, trackURI string,
	positionMs int64,
	wasPlaying bool,
) error {
	wasPlayingInt := 0
	if wasPlaying {
		wasPlayingInt = 1
	}
	const q = `
UPDATE active_sessions
SET volume = ?, context_uri = ?, track_uri = ?, position_ms = ?, was_playing = ?, updated_at = ?
WHERE guild_id = ?;`

	if _, err := s.db.ExecContext(
		ctx,
		q,
		volume,
		contextURI,
		trackURI,
		positionMs,
		wasPlayingInt,
		time.Now().Unix(),
		guildID,
	); err != nil {
		return fmt.Errorf("update playback %s: %w", guildID, err)
	}
	return nil
}

// UpdatePosition updates only position_ms and updated_at for an active guild session.
func (s *Store) UpdatePosition(ctx context.Context, guildID string, positionMs int64) error {
	if positionMs < 0 {
		positionMs = 0
	}
	const q = `UPDATE active_sessions SET position_ms = ?, updated_at = ? WHERE guild_id = ?;`
	if _, err := s.db.ExecContext(ctx, q, positionMs, time.Now().Unix(), guildID); err != nil {
		return fmt.Errorf("update position %s: %w", guildID, err)
	}
	return nil
}

// UpdateExternalPlayback persists active YouTube/SoundCloud playback metadata and position for guildID.
// Passing item == nil clears all ext_* columns.
func (s *Store) UpdateExternalPlayback(
	ctx context.Context,
	guildID string,
	item *QueueItem,
	positionMs int64,
	wasPlaying, paused bool,
) error {
	const q = `
UPDATE active_sessions
SET ext_source = ?, ext_url = ?, ext_title = ?, ext_artist = ?, ext_duration_ms = ?,
    ext_thumbnail_url = ?, ext_position_ms = ?, ext_was_playing = ?, ext_paused = ?, updated_at = ?
WHERE guild_id = ?;`

	var (
		source, url, title, artist, thumb string
		durationMs                        int64
		posMs                             int64
		wasPlayingInt, pausedInt          int
	)
	if item != nil {
		if positionMs < 0 {
			positionMs = 0
		}
		source = item.Source
		url = item.URL
		title = item.Title
		artist = item.Artist
		durationMs = item.DurationMs
		thumb = item.ThumbnailURL
		posMs = positionMs
		wasPlayingInt = boolToInt(wasPlaying)
		pausedInt = boolToInt(paused)
	}

	if _, err := s.db.ExecContext(
		ctx,
		q,
		source,
		url,
		title,
		artist,
		durationMs,
		thumb,
		posMs,
		wasPlayingInt,
		pausedInt,
		time.Now().Unix(),
		guildID,
	); err != nil {
		return fmt.Errorf("update external playback %s: %w", guildID, err)
	}
	return nil
}

// UpdateExternalPosition updates only ext_position_ms and updated_at for an active guild session.
func (s *Store) UpdateExternalPosition(ctx context.Context, guildID string, positionMs int64) error {
	if positionMs < 0 {
		positionMs = 0
	}
	const q = `UPDATE active_sessions SET ext_position_ms = ?, updated_at = ? WHERE guild_id = ?;`
	if _, err := s.db.ExecContext(ctx, q, positionMs, time.Now().Unix(), guildID); err != nil {
		return fmt.Errorf("update external position %s: %w", guildID, err)
	}
	return nil
}

// DeleteSession deletes any saved session for guildID.
func (s *Store) DeleteSession(ctx context.Context, guildID string) error {
	const q = `DELETE FROM active_sessions WHERE guild_id = ?;`
	if _, err := s.db.ExecContext(ctx, q, guildID); err != nil {
		return fmt.Errorf("delete session %s: %w", guildID, err)
	}
	return nil
}

// InsertSongBenchmark persists one completed or interrupted song playback benchmark row.
func (s *Store) InsertSongBenchmark(ctx context.Context, b SongBenchmark) error {
	endedAt := b.EndedAt
	if endedAt.IsZero() {
		endedAt = time.Now()
	}
	startedAt := b.StartedAt
	if startedAt.IsZero() {
		startedAt = endedAt
	}

	const q = `
INSERT INTO song_benchmarks (
	guild_id, track_uri, track_name, artists,
	expected_duration_ms, played_spotify_ms, actual_wall_ms, drift_ms, speed_ratio,
	frames_encoded, frames_sent, frames_dropped, underruns, underrun_skips,
	max_read_gap_ms, min_send_gap_ms, max_send_gap_ms, min_queue_depth, max_queue_depth,
	avg_cpu_pct, peak_cpu_pct, cpu_throttled_ms,
	pause_count, seek_count, end_reason, anomaly,
	started_at, ended_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`

	_, err := s.db.ExecContext(
		ctx,
		q,
		b.GuildID,
		b.TrackURI,
		b.TrackName,
		b.Artists,
		b.ExpectedDurationMs,
		b.PlayedSpotifyMs,
		b.ActualWallMs,
		b.DriftMs,
		b.SpeedRatio,
		b.FramesEncoded,
		b.FramesSent,
		b.FramesDropped,
		b.Underruns,
		b.UnderrunSkips,
		b.MaxReadGapMs,
		b.MinSendGapMs,
		b.MaxSendGapMs,
		b.MinQueueDepth,
		b.MaxQueueDepth,
		b.AvgCPUPct,
		b.PeakCPUPct,
		b.CPUThrottledMs,
		b.PauseCount,
		b.SeekCount,
		b.EndReason,
		b.Anomaly,
		startedAt.UnixMilli(),
		endedAt.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("insert song benchmark %s (%s): %w", b.GuildID, b.TrackURI, err)
	}
	return nil
}

// ListSongBenchmarks returns the most recent song benchmarks for guildID ordered newest-first.
func (s *Store) ListSongBenchmarks(ctx context.Context, guildID string, limit int) ([]SongBenchmark, error) {
	if limit <= 0 {
		limit = 5
	} else if limit > 50 {
		limit = 50
	}

	const q = `
SELECT
	id, guild_id, track_uri, track_name, artists,
	expected_duration_ms, played_spotify_ms, actual_wall_ms, drift_ms, speed_ratio,
	frames_encoded, frames_sent, frames_dropped, underruns, underrun_skips,
	max_read_gap_ms, min_send_gap_ms, max_send_gap_ms, min_queue_depth, max_queue_depth,
	avg_cpu_pct, peak_cpu_pct, cpu_throttled_ms,
	pause_count, seek_count, end_reason, anomaly,
	started_at, ended_at
FROM song_benchmarks
WHERE guild_id = ?
ORDER BY ended_at DESC, id DESC
LIMIT ?;`

	rows, err := s.db.QueryContext(ctx, q, guildID, limit)
	if err != nil {
		return nil, fmt.Errorf("list song benchmarks %s: %w", guildID, err)
	}
	defer rows.Close()

	var out []SongBenchmark
	for rows.Next() {
		var (
			b            SongBenchmark
			startedMilli int64
			endedMilli   int64
		)
		if err := rows.Scan(
			&b.ID,
			&b.GuildID,
			&b.TrackURI,
			&b.TrackName,
			&b.Artists,
			&b.ExpectedDurationMs,
			&b.PlayedSpotifyMs,
			&b.ActualWallMs,
			&b.DriftMs,
			&b.SpeedRatio,
			&b.FramesEncoded,
			&b.FramesSent,
			&b.FramesDropped,
			&b.Underruns,
			&b.UnderrunSkips,
			&b.MaxReadGapMs,
			&b.MinSendGapMs,
			&b.MaxSendGapMs,
			&b.MinQueueDepth,
			&b.MaxQueueDepth,
			&b.AvgCPUPct,
			&b.PeakCPUPct,
			&b.CPUThrottledMs,
			&b.PauseCount,
			&b.SeekCount,
			&b.EndReason,
			&b.Anomaly,
			&startedMilli,
			&endedMilli,
		); err != nil {
			return nil, fmt.Errorf("scan song benchmark: %w", err)
		}
		b.StartedAt = time.UnixMilli(startedMilli).UTC()
		b.EndedAt = time.UnixMilli(endedMilli).UTC()
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate song benchmarks: %w", err)
	}
	return out, nil
}

// Enqueue appends a track to guildID's playback queue and returns the persisted item with ID populated.
func (s *Store) Enqueue(ctx context.Context, item QueueItem) (QueueItem, error) {
	createdAt := item.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return QueueItem{}, fmt.Errorf("begin enqueue tx %s: %w", item.GuildID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var maxSort sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(sort_order) FROM play_queue WHERE guild_id = ?;`, item.GuildID).Scan(&maxSort); err != nil {
		return QueueItem{}, fmt.Errorf("enqueue max sort_order %s: %w", item.GuildID, err)
	}
	sortOrder := int64(1000)
	if maxSort.Valid {
		sortOrder = maxSort.Int64 + 1000
		if sortOrder == 0 {
			sortOrder = 1000
		}
	}

	const q = `
INSERT INTO play_queue (
	guild_id, source, url, title, artist, duration_ms, thumbnail_url, requested_by, created_at, sort_order
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`

	res, err := tx.ExecContext(
		ctx,
		q,
		item.GuildID,
		item.Source,
		item.URL,
		item.Title,
		item.Artist,
		item.DurationMs,
		item.ThumbnailURL,
		item.RequestedBy,
		createdAt.UnixMilli(),
		sortOrder,
	)
	if err != nil {
		return QueueItem{}, fmt.Errorf("enqueue item %s: %w", item.GuildID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return QueueItem{}, fmt.Errorf("enqueue last insert id %s: %w", item.GuildID, err)
	}
	if err := tx.Commit(); err != nil {
		return QueueItem{}, fmt.Errorf("commit enqueue tx %s: %w", item.GuildID, err)
	}
	item.ID = id
	item.CreatedAt = createdAt
	return item, nil
}

// EnqueueFront inserts a track at position #1 of guildID's playback queue (for play_next).
func (s *Store) EnqueueFront(ctx context.Context, item QueueItem) (QueueItem, error) {
	createdAt := item.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return QueueItem{}, fmt.Errorf("begin enqueue front tx %s: %w", item.GuildID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var minSort sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(sort_order) FROM play_queue WHERE guild_id = ?;`, item.GuildID).Scan(&minSort); err != nil {
		return QueueItem{}, fmt.Errorf("enqueue front min sort_order %s: %w", item.GuildID, err)
	}
	sortOrder := int64(1000)
	if minSort.Valid {
		sortOrder = minSort.Int64 - 1000
		if sortOrder == 0 {
			sortOrder = -1000
		}
	}

	const q = `
INSERT INTO play_queue (
	guild_id, source, url, title, artist, duration_ms, thumbnail_url, requested_by, created_at, sort_order
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`

	res, err := tx.ExecContext(
		ctx,
		q,
		item.GuildID,
		item.Source,
		item.URL,
		item.Title,
		item.Artist,
		item.DurationMs,
		item.ThumbnailURL,
		item.RequestedBy,
		createdAt.UnixMilli(),
		sortOrder,
	)
	if err != nil {
		return QueueItem{}, fmt.Errorf("enqueue front item %s: %w", item.GuildID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return QueueItem{}, fmt.Errorf("enqueue front last insert id %s: %w", item.GuildID, err)
	}
	if err := tx.Commit(); err != nil {
		return QueueItem{}, fmt.Errorf("commit enqueue front tx %s: %w", item.GuildID, err)
	}
	item.ID = id
	item.CreatedAt = createdAt
	return item, nil
}

// ListQueue returns all queued tracks for guildID ordered by queue position (sort_order ASC, id ASC).
func (s *Store) ListQueue(ctx context.Context, guildID string) ([]QueueItem, error) {
	const q = `
SELECT id, guild_id, source, url, title, artist, duration_ms, thumbnail_url, requested_by, created_at
FROM play_queue
WHERE guild_id = ?
ORDER BY sort_order ASC, id ASC;`

	rows, err := s.db.QueryContext(ctx, q, guildID)
	if err != nil {
		return nil, fmt.Errorf("list queue %s: %w", guildID, err)
	}
	defer rows.Close()

	var out []QueueItem
	for rows.Next() {
		item, err := scanQueueItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan queue item: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate queue %s: %w", guildID, err)
	}
	return out, nil
}

// QueueCount returns the number of items waiting in guildID's playback queue.
func (s *Store) QueueCount(ctx context.Context, guildID string) (int, error) {
	const q = `SELECT COUNT(*) FROM play_queue WHERE guild_id = ?;`
	var count int
	if err := s.db.QueryRowContext(ctx, q, guildID).Scan(&count); err != nil {
		return 0, fmt.Errorf("queue count %s: %w", guildID, err)
	}
	return count, nil
}

// PopNextQueueItem atomically removes and returns the first queued item for guildID, or (nil, nil) if empty.
func (s *Store) PopNextQueueItem(ctx context.Context, guildID string) (*QueueItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin pop queue tx %s: %w", guildID, err)
	}
	defer func() { _ = tx.Rollback() }()

	const selectQ = `
SELECT id, guild_id, source, url, title, artist, duration_ms, thumbnail_url, requested_by, created_at
FROM play_queue
WHERE guild_id = ?
ORDER BY sort_order ASC, id ASC
LIMIT 1;`

	item, err := scanQueueItem(tx.QueryRowContext(ctx, selectQ, guildID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("select next queue item %s: %w", guildID, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM play_queue WHERE id = ?;`, item.ID); err != nil {
		return nil, fmt.Errorf("delete popped queue item %d: %w", item.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit pop queue tx %s: %w", guildID, err)
	}
	return &item, nil
}

// RemoveQueueItemAt removes and returns the 1-based position-th item from guildID's queue, or (nil, nil) if out of range.
func (s *Store) RemoveQueueItemAt(ctx context.Context, guildID string, position int) (*QueueItem, error) {
	if position < 1 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin remove queue tx %s: %w", guildID, err)
	}
	defer func() { _ = tx.Rollback() }()

	const selectQ = `
SELECT id, guild_id, source, url, title, artist, duration_ms, thumbnail_url, requested_by, created_at
FROM play_queue
WHERE guild_id = ?
ORDER BY sort_order ASC, id ASC
LIMIT 1 OFFSET ?;`

	item, err := scanQueueItem(tx.QueryRowContext(ctx, selectQ, guildID, position-1))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("select queue item at %d for %s: %w", position, guildID, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM play_queue WHERE id = ?;`, item.ID); err != nil {
		return nil, fmt.Errorf("delete queue item %d: %w", item.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit remove queue tx %s: %w", guildID, err)
	}
	return &item, nil
}

// MoveQueueItem moves the 1-based fromPos item to 1-based toPos inside guildID's queue and re-normalizes sort_order.
// Returns (nil, nil) if fromPos or toPos is out of range.
func (s *Store) MoveQueueItem(ctx context.Context, guildID string, fromPos, toPos int) (*QueueItem, error) {
	if fromPos < 1 || toPos < 1 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin move queue tx %s: %w", guildID, err)
	}
	defer func() { _ = tx.Rollback() }()

	const selectQ = `
SELECT id, guild_id, source, url, title, artist, duration_ms, thumbnail_url, requested_by, created_at
FROM play_queue
WHERE guild_id = ?
ORDER BY sort_order ASC, id ASC;`

	rows, err := tx.QueryContext(ctx, selectQ, guildID)
	if err != nil {
		return nil, fmt.Errorf("list queue for move %s: %w", guildID, err)
	}
	var items []QueueItem
	for rows.Next() {
		it, err := scanQueueItem(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan queue item for move: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate queue for move %s: %w", guildID, err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close queue rows for move %s: %w", guildID, err)
	}

	if fromPos > len(items) || toPos > len(items) {
		return nil, nil
	}

	fromIdx := fromPos - 1
	toIdx := toPos - 1
	moved := items[fromIdx]
	if fromIdx != toIdx {
		reordered := make([]QueueItem, 0, len(items))
		for i, it := range items {
			if i != fromIdx {
				reordered = append(reordered, it)
			}
		}
		reordered = append(reordered, QueueItem{})
		copy(reordered[toIdx+1:], reordered[toIdx:])
		reordered[toIdx] = moved

		for i, it := range reordered {
			sortOrder := int64(i+1) * 1000
			if _, err := tx.ExecContext(ctx, `UPDATE play_queue SET sort_order = ? WHERE id = ?;`, sortOrder, it.ID); err != nil {
				return nil, fmt.Errorf("update moved queue item %d: %w", it.ID, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit move queue tx %s: %w", guildID, err)
		}
	}
	return &moved, nil
}

// ShuffleQueue randomly shuffles sort_order of all queued items for guildID inside a transaction and returns the count shuffled.
func (s *Store) ShuffleQueue(ctx context.Context, guildID string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin shuffle queue tx %s: %w", guildID, err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM play_queue WHERE guild_id = ? ORDER BY sort_order ASC, id ASC;`, guildID)
	if err != nil {
		return 0, fmt.Errorf("select queue ids for shuffle %s: %w", guildID, err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan queue id for shuffle: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate queue ids for shuffle %s: %w", guildID, err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close queue rows for shuffle %s: %w", guildID, err)
	}

	n := len(ids)
	if n == 0 {
		return 0, nil
	}
	if n > 1 {
		rand.Shuffle(n, func(i, j int) {
			ids[i], ids[j] = ids[j], ids[i]
		})
	}
	for i, id := range ids {
		sortOrder := int64(i+1) * 1000
		if _, err := tx.ExecContext(ctx, `UPDATE play_queue SET sort_order = ? WHERE id = ?;`, sortOrder, id); err != nil {
			return 0, fmt.Errorf("update shuffled queue item %d: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit shuffle queue tx %s: %w", guildID, err)
	}
	return n, nil
}

// ClearQueue removes all queued tracks for guildID and returns the number of removed items.
func (s *Store) ClearQueue(ctx context.Context, guildID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM play_queue WHERE guild_id = ?;`, guildID)
	if err != nil {
		return 0, fmt.Errorf("clear queue %s: %w", guildID, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// SaveLastPlayback persists a guild's last active track/position for /rejoin (default 24h TTL)
// and opportunistically deletes any expired rows.
func (s *Store) SaveLastPlayback(ctx context.Context, rec LastPlayback) error {
	now := time.Now().UTC()
	leftAt := rec.LeftAt.UTC()
	if leftAt.IsZero() {
		leftAt = now
	}
	expiresAt := rec.ExpiresAt.UTC()
	if expiresAt.IsZero() {
		expiresAt = leftAt.Add(LastPlaybackTTL)
	}
	if rec.PositionMs < 0 {
		rec.PositionMs = 0
	}
	if rec.ExtPositionMs < 0 {
		rec.ExtPositionMs = 0
	}

	const q = `
INSERT INTO last_playback (
	` + lastPlaybackColumns + `
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(guild_id) DO UPDATE SET
	owner_user_id     = excluded.owner_user_id,
	volume            = excluded.volume,
	audio_only        = excluded.audio_only,
	context_uri       = excluded.context_uri,
	track_uri         = excluded.track_uri,
	track_title       = excluded.track_title,
	track_artist      = excluded.track_artist,
	position_ms       = excluded.position_ms,
	ext_source        = excluded.ext_source,
	ext_url           = excluded.ext_url,
	ext_title         = excluded.ext_title,
	ext_artist        = excluded.ext_artist,
	ext_duration_ms   = excluded.ext_duration_ms,
	ext_thumbnail_url = excluded.ext_thumbnail_url,
	ext_position_ms   = excluded.ext_position_ms,
	left_at           = excluded.left_at,
	expires_at        = excluded.expires_at;`

	if _, err := s.db.ExecContext(
		ctx,
		q,
		rec.GuildID,
		rec.OwnerUserID,
		rec.Volume,
		boolToInt(rec.AudioOnly),
		rec.ContextURI,
		rec.TrackURI,
		rec.TrackTitle,
		rec.TrackArtist,
		rec.PositionMs,
		rec.ExtSource,
		rec.ExtURL,
		rec.ExtTitle,
		rec.ExtArtist,
		rec.ExtDurationMs,
		rec.ExtThumbnailURL,
		rec.ExtPositionMs,
		leftAt.Unix(),
		expiresAt.Unix(),
	); err != nil {
		return fmt.Errorf("save last playback %s: %w", rec.GuildID, err)
	}
	_, _ = s.PruneExpiredLastPlayback(ctx, now)
	return nil
}

// GetLastPlayback returns the non-expired last playback snapshot for guildID.
// If the stored record has passed its 24h expiration, it is deleted and (nil, nil) is returned.
func (s *Store) GetLastPlayback(ctx context.Context, guildID string) (*LastPlayback, error) {
	const q = `
SELECT ` + lastPlaybackColumns + `
FROM last_playback
WHERE guild_id = ?;`

	rec, err := scanLastPlayback(s.db.QueryRowContext(ctx, q, guildID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get last playback %s: %w", guildID, err)
	}
	if !time.Now().UTC().Before(rec.ExpiresAt) {
		_ = s.DeleteLastPlayback(ctx, guildID)
		return nil, nil
	}
	return &rec, nil
}

// DeleteLastPlayback deletes the stored last playback snapshot for guildID.
func (s *Store) DeleteLastPlayback(ctx context.Context, guildID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM last_playback WHERE guild_id = ?;`, guildID); err != nil {
		return fmt.Errorf("delete last playback %s: %w", guildID, err)
	}
	return nil
}

// PruneExpiredLastPlayback deletes all last_playback records whose expires_at <= now.
func (s *Store) PruneExpiredLastPlayback(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM last_playback WHERE expires_at <= ?;`, now.Unix())
	if err != nil {
		return 0, fmt.Errorf("prune expired last playback: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// Close checkpoints the WAL and closes the underlying SQLite database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, _ = s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);")
	cancel()
	return s.db.Close()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSavedSession(scanner rowScanner) (SavedSession, error) {
	var (
		sess             SavedSession
		wasPlayingInt    int
		audioOnlyInt     int
		extWasPlayingInt int
		extPausedInt     int
		updatedUnix      int64
	)
	err := scanner.Scan(
		&sess.GuildID,
		&sess.ChannelID,
		&sess.OwnerUserID,
		&sess.Volume,
		&sess.ContextURI,
		&sess.TrackURI,
		&sess.PositionMs,
		&wasPlayingInt,
		&audioOnlyInt,
		&sess.ExtSource,
		&sess.ExtURL,
		&sess.ExtTitle,
		&sess.ExtArtist,
		&sess.ExtDurationMs,
		&sess.ExtThumbnailURL,
		&sess.ExtPositionMs,
		&extWasPlayingInt,
		&extPausedInt,
		&updatedUnix,
	)
	if err != nil {
		return SavedSession{}, err
	}
	sess.WasPlaying = wasPlayingInt != 0
	sess.AudioOnly = audioOnlyInt != 0
	sess.ExtWasPlaying = extWasPlayingInt != 0
	sess.ExtPaused = extPausedInt != 0
	sess.UpdatedAt = time.Unix(updatedUnix, 0).UTC()
	return sess, nil
}

func scanQueueItem(scanner rowScanner) (QueueItem, error) {
	var item QueueItem
	var createdMilli int64
	err := scanner.Scan(
		&item.ID,
		&item.GuildID,
		&item.Source,
		&item.URL,
		&item.Title,
		&item.Artist,
		&item.DurationMs,
		&item.ThumbnailURL,
		&item.RequestedBy,
		&createdMilli,
	)
	if err != nil {
		return QueueItem{}, err
	}
	item.CreatedAt = time.UnixMilli(createdMilli).UTC()
	return item, nil
}

func scanLastPlayback(scanner rowScanner) (LastPlayback, error) {
	var (
		rec          LastPlayback
		audioOnlyInt int
		leftUnix     int64
		expiresUnix  int64
	)
	err := scanner.Scan(
		&rec.GuildID,
		&rec.OwnerUserID,
		&rec.Volume,
		&audioOnlyInt,
		&rec.ContextURI,
		&rec.TrackURI,
		&rec.TrackTitle,
		&rec.TrackArtist,
		&rec.PositionMs,
		&rec.ExtSource,
		&rec.ExtURL,
		&rec.ExtTitle,
		&rec.ExtArtist,
		&rec.ExtDurationMs,
		&rec.ExtThumbnailURL,
		&rec.ExtPositionMs,
		&leftUnix,
		&expiresUnix,
	)
	if err != nil {
		return LastPlayback{}, err
	}
	rec.AudioOnly = audioOnlyInt != 0
	rec.LeftAt = time.Unix(leftUnix, 0).UTC()
	rec.ExpiresAt = time.Unix(expiresUnix, 0).UTC()
	return rec, nil
}

// RecordPlayHistory inserts a played track into the server's play_history table, skipping
// consecutive duplicates of the same track and pruning entries beyond MaxPlayHistoryPerGuild.
// It returns true when a new history row was inserted.
func (s *Store) RecordPlayHistory(ctx context.Context, item PlayHistoryItem) (bool, error) {
	guildID := strings.TrimSpace(item.GuildID)
	url := strings.TrimSpace(item.URL)
	title := strings.TrimSpace(item.Title)
	artist := strings.TrimSpace(item.Artist)
	if guildID == "" {
		return false, fmt.Errorf("play history guild_id is required")
	}
	if url == "" && title == "" {
		return false, nil
	}
	playedAt := item.PlayedAt
	if playedAt.IsZero() {
		playedAt = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin record play history %s: %w", guildID, err)
	}
	defer tx.Rollback() //nolint:errcheck

	var lastURL, lastTitle, lastArtist string
	err = tx.QueryRowContext(
		ctx,
		`SELECT url, title, artist FROM play_history WHERE guild_id = ? ORDER BY id DESC LIMIT 1;`,
		guildID,
	).Scan(&lastURL, &lastTitle, &lastArtist)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("check latest play history %s: %w", guildID, err)
	}
	if err == nil {
		if url != "" && strings.EqualFold(strings.TrimSpace(lastURL), url) {
			return false, nil
		}
		if url == "" && strings.EqualFold(strings.TrimSpace(lastTitle), title) && strings.EqualFold(strings.TrimSpace(lastArtist), artist) {
			return false, nil
		}
	}

	const insertQ = `
INSERT INTO play_history (guild_id, source, url, title, artist, duration_ms, requested_by, played_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);`
	if _, err := tx.ExecContext(
		ctx,
		insertQ,
		guildID,
		strings.TrimSpace(item.Source),
		url,
		title,
		artist,
		item.DurationMs,
		strings.TrimSpace(item.RequestedBy),
		playedAt.UnixMilli(),
	); err != nil {
		return false, fmt.Errorf("insert play history %s: %w", guildID, err)
	}

	const pruneQ = `
DELETE FROM play_history
WHERE guild_id = ?
  AND id NOT IN (
    SELECT id FROM play_history
    WHERE guild_id = ?
    ORDER BY played_at DESC, id DESC
    LIMIT ?
  );`
	if _, err := tx.ExecContext(ctx, pruneQ, guildID, guildID, MaxPlayHistoryPerGuild); err != nil {
		return false, fmt.Errorf("prune play history %s: %w", guildID, err)
	}

	const incrMetricQ = `
INSERT INTO bot_metrics (key, value) VALUES ('songs_played', 1)
ON CONFLICT(key) DO UPDATE SET value = value + 1;`
	if _, err := tx.ExecContext(ctx, incrMetricQ); err != nil {
		return false, fmt.Errorf("increment songs_played metric: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit play history %s: %w", guildID, err)
	}
	return true, nil
}

// ListPlayHistory returns recently played tracks for guildID ordered newest-first.
// When query is non-empty, results are filtered case-insensitively against title and artist.
func (s *Store) ListPlayHistory(ctx context.Context, guildID, query string, limit int) ([]PlayHistoryItem, error) {
	if limit <= 0 {
		limit = 10
	} else if limit > 25 {
		limit = 25
	}

	trimmedQuery := strings.TrimSpace(query)
	var (
		rows *sql.Rows
		err  error
	)
	if trimmedQuery != "" {
		likePattern := "%" + escapeSQLLike(strings.ToLower(trimmedQuery)) + "%"
		const q = `
SELECT id, guild_id, source, url, title, artist, duration_ms, requested_by, played_at
FROM play_history
WHERE guild_id = ?
  AND (LOWER(title) LIKE ? ESCAPE '\' OR LOWER(artist) LIKE ? ESCAPE '\')
ORDER BY played_at DESC, id DESC
LIMIT ?;`
		rows, err = s.db.QueryContext(ctx, q, guildID, likePattern, likePattern, limit)
	} else {
		const q = `
SELECT id, guild_id, source, url, title, artist, duration_ms, requested_by, played_at
FROM play_history
WHERE guild_id = ?
ORDER BY played_at DESC, id DESC
LIMIT ?;`
		rows, err = s.db.QueryContext(ctx, q, guildID, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list play history %s: %w", guildID, err)
	}
	defer rows.Close()

	var out []PlayHistoryItem
	for rows.Next() {
		item, err := scanPlayHistoryItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan play history %s: %w", guildID, err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate play history %s: %w", guildID, err)
	}
	return out, nil
}

func scanPlayHistoryItem(scanner rowScanner) (PlayHistoryItem, error) {
	var (
		item        PlayHistoryItem
		playedMilli int64
	)
	if err := scanner.Scan(
		&item.ID,
		&item.GuildID,
		&item.Source,
		&item.URL,
		&item.Title,
		&item.Artist,
		&item.DurationMs,
		&item.RequestedBy,
		&playedMilli,
	); err != nil {
		return PlayHistoryItem{}, err
	}
	item.PlayedAt = time.UnixMilli(playedMilli).UTC()
	return item, nil
}

func escapeSQLLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// GetTotalSongsPlayed returns the cumulative number of tracks played across all servers.
func (s *Store) GetTotalSongsPlayed(ctx context.Context) (int64, error) {
	var total int64
	err := s.db.QueryRowContext(
		ctx,
		`SELECT COALESCE((SELECT value FROM bot_metrics WHERE key = 'songs_played'), 0);`,
	).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("query total songs played: %w", err)
	}
	return total, nil
}

// YouTubeCookieRecord stores a Discord user's linked YouTube browser cookies in SQLite.
type YouTubeCookieRecord struct {
	DiscordUserID string
	AccountLabel  string
	CookiesJSON   string
	UpdatedAt     time.Time
}

// SaveYouTubeCookies upserts a Discord user's YouTube cookies into SQLite.
func (s *Store) SaveYouTubeCookies(ctx context.Context, rec YouTubeCookieRecord) error {
	userID := strings.TrimSpace(rec.DiscordUserID)
	if userID == "" {
		return fmt.Errorf("discord_user_id is required")
	}
	if strings.TrimSpace(rec.CookiesJSON) == "" {
		return fmt.Errorf("cookies_json is required")
	}
	updatedAt := rec.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}

	const q = `
INSERT INTO youtube_cookies (discord_user_id, account_label, cookies_json, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(discord_user_id) DO UPDATE SET
	account_label = excluded.account_label,
	cookies_json  = excluded.cookies_json,
	updated_at    = excluded.updated_at;`

	_, err := s.db.ExecContext(ctx, q, userID, strings.TrimSpace(rec.AccountLabel), rec.CookiesJSON, updatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("save youtube cookies for user %s: %w", userID, err)
	}
	return nil
}

// GetYouTubeCookies retrieves a Discord user's linked YouTube cookies, or (nil, nil) if not linked.
func (s *Store) GetYouTubeCookies(ctx context.Context, discordUserID string) (*YouTubeCookieRecord, error) {
	userID := strings.TrimSpace(discordUserID)
	if userID == "" {
		return nil, nil
	}

	const q = `
SELECT discord_user_id, account_label, cookies_json, updated_at
FROM youtube_cookies
WHERE discord_user_id = ?;`

	var (
		rec       YouTubeCookieRecord
		updatedMs int64
	)
	err := s.db.QueryRowContext(ctx, q, userID).Scan(&rec.DiscordUserID, &rec.AccountLabel, &rec.CookiesJSON, &updatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get youtube cookies for user %s: %w", userID, err)
	}
	rec.UpdatedAt = time.UnixMilli(updatedMs).UTC()
	return &rec, nil
}

// YouTubeLinkStatus reports whether a Discord user has linked YouTube cookies in SQLite.
func (s *Store) YouTubeLinkStatus(ctx context.Context, discordUserID string) (linked bool, accountLabel string, updatedAt time.Time, err error) {
	userID := strings.TrimSpace(discordUserID)
	if userID == "" {
		return false, "", time.Time{}, nil
	}
	const q = `SELECT account_label, updated_at FROM youtube_cookies WHERE discord_user_id = ?;`
	var updatedMs int64
	scanErr := s.db.QueryRowContext(ctx, q, userID).Scan(&accountLabel, &updatedMs)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return false, "", time.Time{}, nil
	}
	if scanErr != nil {
		return false, "", time.Time{}, fmt.Errorf("query youtube link status for user %s: %w", userID, scanErr)
	}
	return true, accountLabel, time.UnixMilli(updatedMs).UTC(), nil
}

// DeleteYouTubeCookies removes a Discord user's linked YouTube cookies from SQLite.
func (s *Store) DeleteYouTubeCookies(ctx context.Context, discordUserID string) error {
	userID := strings.TrimSpace(discordUserID)
	if userID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM youtube_cookies WHERE discord_user_id = ?;`, userID)
	if err != nil {
		return fmt.Errorf("delete youtube cookies for user %s: %w", userID, err)
	}
	return nil
}

