package spotify

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	librespot "github.com/devgianlu/go-librespot"
)

// FileStateStore persists go-librespot's AppState atomically as JSON on disk.
type FileStateStore struct {
	mu   sync.Mutex
	path string
}

// NewFileStateStore creates a state store backed by the given JSON file path.
func NewFileStateStore(path string) *FileStateStore {
	return &FileStateStore{path: path}
}

// Load reads persisted AppState or returns a fresh empty state if none exists yet.
func (s *FileStateStore) Load() (*librespot.AppState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &librespot.AppState{}, nil
		}
		return nil, fmt.Errorf("read spotify state %q: %w", s.path, err)
	}
	if len(data) == 0 {
		return &librespot.AppState{}, nil
	}

	var st librespot.AppState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse spotify state %q: %w", s.path, err)
	}
	return &st, nil
}

// Save atomically writes AppState to disk using a temporary file and rename.
func (s *FileStateStore) Save(st *librespot.AppState) error {
	if st == nil {
		return fmt.Errorf("cannot save nil spotify state")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	st.Lock()
	data, err := json.MarshalIndent(st, "", "  ")
	st.Unlock()
	if err != nil {
		return fmt.Errorf("marshal spotify state: %w", err)
	}

	tmpPath := s.path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp state file: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}

	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("replace spotify state %q: %w", s.path, err)
	}
	cleanup = false
	return nil
}
