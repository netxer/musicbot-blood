package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS active_sessions (
	guild_id      TEXT PRIMARY KEY,
	channel_id    TEXT NOT NULL,
	owner_user_id TEXT NOT NULL,
	volume        INTEGER NOT NULL DEFAULT 80,
	context_uri   TEXT NOT NULL DEFAULT '',
	track_uri     TEXT NOT NULL DEFAULT '',
	position_ms   INTEGER NOT NULL DEFAULT 0,
	was_playing   INTEGER NOT NULL DEFAULT 0,
	updated_at    INTEGER NOT NULL
);`

// SavedSession represents one server's persisted voice channel and Spotify playback state.
type SavedSession struct {
	GuildID     string
	ChannelID   string
	OwnerUserID string
	Volume      int
	ContextURI  string
	TrackURI    string
	PositionMs  int64
	WasPlaying  bool
	UpdatedAt   time.Time
}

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

	return &Store{db: db}, nil
}

// UpsertSession inserts or updates a server's active voice and playback state.
func (s *Store) UpsertSession(ctx context.Context, sess SavedSession) error {
	updatedAt := sess.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	wasPlaying := 0
	if sess.WasPlaying {
		wasPlaying = 1
	}

	const q = `
INSERT INTO active_sessions (
	guild_id, channel_id, owner_user_id, volume, context_uri, track_uri, position_ms, was_playing, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(guild_id) DO UPDATE SET
	channel_id    = excluded.channel_id,
	owner_user_id = excluded.owner_user_id,
	volume        = excluded.volume,
	context_uri   = excluded.context_uri,
	track_uri     = excluded.track_uri,
	position_ms   = excluded.position_ms,
	was_playing   = excluded.was_playing,
	updated_at    = excluded.updated_at;`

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
		wasPlaying,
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
SELECT guild_id, channel_id, owner_user_id, volume, context_uri, track_uri, position_ms, was_playing, updated_at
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
SELECT guild_id, channel_id, owner_user_id, volume, context_uri, track_uri, position_ms, was_playing, updated_at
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

// DeleteSession deletes any saved session for guildID.
func (s *Store) DeleteSession(ctx context.Context, guildID string) error {
	const q = `DELETE FROM active_sessions WHERE guild_id = ?;`
	if _, err := s.db.ExecContext(ctx, q, guildID); err != nil {
		return fmt.Errorf("delete session %s: %w", guildID, err)
	}
	return nil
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
	var sess SavedSession
	var wasPlayingInt int
	var updatedUnix int64
	err := scanner.Scan(
		&sess.GuildID,
		&sess.ChannelID,
		&sess.OwnerUserID,
		&sess.Volume,
		&sess.ContextURI,
		&sess.TrackURI,
		&sess.PositionMs,
		&wasPlayingInt,
		&updatedUnix,
	)
	if err != nil {
		return SavedSession{}, err
	}
	sess.WasPlaying = wasPlayingInt != 0
	sess.UpdatedAt = time.Unix(updatedUnix, 0).UTC()
	return sess, nil
}
