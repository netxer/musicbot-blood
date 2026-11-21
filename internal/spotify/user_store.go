package spotify

import (
	"fmt"
	"os"
	"path/filepath"
)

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

func userStatePath(dataDir, userID string) string {
	return filepath.Join(userDir(dataDir, userID), "state.json")
}

func userCacheDir(dataDir, userID string) string {
	return filepath.Join(userDir(dataDir, userID), "cache")
}

func readLinkStatusFromDisk(dataDir, userID string) (LinkStatus, error) {
	if err := validateUserID(userID); err != nil {
		return LinkStatus{}, err
	}
	store := NewFileStateStore(userStatePath(dataDir, userID))
	st, err := store.Load()
	if err != nil {
		return LinkStatus{}, err
	}
	if len(st.Credentials.Data) > 0 {
		return LinkStatus{
			Linked:   true,
			Username: st.Credentials.Username,
		}, nil
	}
	return LinkStatus{}, nil
}

func deleteUserData(dataDir, userID string) error {
	if err := validateUserID(userID); err != nil {
		return err
	}
	return os.RemoveAll(userDir(dataDir, userID))
}
