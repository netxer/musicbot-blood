package spotify

import (
	"encoding/json"
	"path/filepath"
	"testing"

	librespot "github.com/devgianlu/go-librespot"
)

func TestFileStateStore_LoadMissingAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	store := NewFileStateStore(path)

	initial, err := store.Load()
	if err != nil {
		t.Fatalf("Load missing file failed: %v", err)
	}
	if initial.DeviceId != "" || initial.LastVolume != nil {
		t.Fatalf("expected empty initial state, got %+v", initial)
	}

	vol := uint32(42000)
	st := &librespot.AppState{
		DeviceId:     "deadbeef01234567",
		EventManager: json.RawMessage(`{"seq":4}`),
		LastVolume:   &vol,
	}
	st.Credentials.Username = "alice"
	st.Credentials.Data = []byte("oauth-blob")

	if err := store.Save(st); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load after Save failed: %v", err)
	}
	if loaded.DeviceId != st.DeviceId {
		t.Fatalf("DeviceId = %q, want %q", loaded.DeviceId, st.DeviceId)
	}
	if loaded.Credentials.Username != "alice" || string(loaded.Credentials.Data) != "oauth-blob" {
		t.Fatalf("Credentials mismatch: %+v", loaded.Credentials)
	}
	if loaded.LastVolume == nil || *loaded.LastVolume != vol {
		t.Fatalf("LastVolume mismatch: %v", loaded.LastVolume)
	}

	// Overwrite atomically with updated volume.
	vol2 := uint32(12000)
	loaded.LastVolume = &vol2
	if err := store.Save(loaded); err != nil {
		t.Fatalf("second Save failed: %v", err)
	}
	reloaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load after overwrite failed: %v", err)
	}
	if reloaded.LastVolume == nil || *reloaded.LastVolume != vol2 {
		t.Fatalf("LastVolume after overwrite = %v, want %d", reloaded.LastVolume, vol2)
	}
}

func TestUserStore_ValidateAndLinkLifecycle(t *testing.T) {
	if err := validateUserID("../etc"); err == nil {
		t.Fatal("expected path traversal user ID to fail")
	}
	if err := validateUserID(""); err == nil {
		t.Fatal("expected empty user ID to fail")
	}
	if err := validateUserID("123456789012345678"); err != nil {
		t.Fatalf("unexpected error for valid snowflake: %v", err)
	}

	dataDir := t.TempDir()
	userID := "123456789012345678"

	st, err := readLinkStatusFromDisk(dataDir, userID)
	if err != nil {
		t.Fatalf("readLinkStatusFromDisk unlinked: %v", err)
	}
	if st.Linked || st.Username != "" {
		t.Fatalf("expected unlinked status, got %+v", st)
	}

	store := NewFileStateStore(userStatePath(dataDir, userID))
	saved := &librespot.AppState{DeviceId: "abcdef"}
	saved.Credentials.Username = "bob"
	saved.Credentials.Data = []byte("token-bytes")
	if err := store.Save(saved); err != nil {
		t.Fatalf("Save user state: %v", err)
	}

	st, err = readLinkStatusFromDisk(dataDir, userID)
	if err != nil {
		t.Fatalf("readLinkStatusFromDisk linked: %v", err)
	}
	if !st.Linked || st.Username != "bob" {
		t.Fatalf("expected linked bob, got %+v", st)
	}

	if err := deleteUserData(dataDir, userID); err != nil {
		t.Fatalf("deleteUserData: %v", err)
	}

	st, err = readLinkStatusFromDisk(dataDir, userID)
	if err != nil {
		t.Fatalf("readLinkStatusFromDisk after unlink: %v", err)
	}
	if st.Linked {
		t.Fatalf("expected unlinked after deleteUserData, got %+v", st)
	}
}
