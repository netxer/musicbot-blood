package spotify

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var userStoreMu sync.RWMutex

// UserTokens holds per-user Spotify OAuth2 tokens and profile metadata persisted on disk.
type UserTokens struct {
	AccessToken   string    `json:"access_token"`
	RefreshToken  string    `json:"refresh_token"`
	ExpiresAt     time.Time `json:"expires_at"`
	SpotifyUserID string    `json:"spotify_user_id"`
	DisplayName   string    `json:"display_name"`
}

func validateUserID(userID string) error {
	if len(userID) == 0 || len(userID) > 32 {
		return fmt.Errorf("invalid Discord user ID %q", userID)
	}
	for i := 0; i < len(userID); i++ {
		if userID[i] < '0' || userID[i] > '9' {
			return fmt.Errorf("invalid Discord user ID %q", userID)
		}
	}
	return nil
}

func userDir(dataDir, userID string) string {
	return filepath.Join(dataDir, "users", userID)
}

func userOAuthPath(dataDir, userID string) string {
	return filepath.Join(userDir(dataDir, userID), "oauth.json")
}

func loadUserTokens(dataDir, userID string) (*UserTokens, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	userStoreMu.RLock()
	defer userStoreMu.RUnlock()
	path := userOAuthPath(dataDir, userID)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotLinked
		}
		return nil, fmt.Errorf("read spotify oauth tokens %q: %w", path, err)
	}
	if len(data) == 0 {
		return nil, ErrNotLinked
	}

	var tok UserTokens
	if err := json.Unmarshal(data, &tok); err != nil {
		return nil, fmt.Errorf("parse spotify oauth tokens %q: %w", path, err)
	}
	if tok.RefreshToken == "" {
		return nil, ErrNotLinked
	}
	return &tok, nil
}

func saveUserTokens(dataDir, userID string, tok *UserTokens) error {
	if err := validateUserID(userID); err != nil {
		return err
	}
	if tok == nil || tok.RefreshToken == "" {
		return fmt.Errorf("cannot save empty spotify oauth tokens")
	}

	userStoreMu.Lock()
	defer userStoreMu.Unlock()

	dir := userDir(dataDir, userID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create user state dir: %w", err)
	}

	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal spotify oauth tokens: %w", err)
	}

	target := userOAuthPath(dataDir, userID)
	f, err := os.CreateTemp(dir, filepath.Base(target)+".*.tmp")
	if err != nil {
		return fmt.Errorf("open temp oauth file: %w", err)
	}
	tmpPath := f.Name()

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp oauth file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp oauth file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp oauth file: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("replace oauth file %q: %w", target, err)
	}
	cleanup = false
	return nil
}

func readLinkStatusFromDisk(dataDir, userID string) (LinkStatus, error) {
	tok, err := loadUserTokens(dataDir, userID)
	if err != nil {
		if errors.Is(err, ErrNotLinked) {
			return LinkStatus{}, nil
		}
		return LinkStatus{}, err
	}
	username := tok.DisplayName
	if username == "" {
		username = tok.SpotifyUserID
	}
	return LinkStatus{
		Linked:   true,
		Username: username,
	}, nil
}

func deleteUserData(dataDir, userID string) error {
	if err := validateUserID(userID); err != nil {
		return err
	}
	userStoreMu.Lock()
	defer userStoreMu.Unlock()
	return os.RemoveAll(userDir(dataDir, userID))
}
