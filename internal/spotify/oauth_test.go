package spotify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOAuthClient_AuthorizeURL(t *testing.T) {
	c := newOAuthClient("cid-123", "csec-456", "http://127.0.0.1:8080/callback", nil)
	raw := c.AuthorizeURL("state-xyz")

	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	q := u.Query()
	if q.Get("response_type") != "code" || q.Get("client_id") != "cid-123" {
		t.Fatalf("unexpected query params: %v", q)
	}
	if q.Get("redirect_uri") != "http://127.0.0.1:8080/callback" || q.Get("state") != "state-xyz" {
		t.Fatalf("unexpected redirect_uri/state: %v", q)
	}
	if !strings.Contains(q.Get("scope"), "streaming") || !strings.Contains(q.Get("scope"), "user-read-private") {
		t.Fatalf("missing required scopes in %q", q.Get("scope"))
	}
}

func TestOAuthClient_ExchangeAndRefresh(t *testing.T) {
	includeProduct := false
	product := ""
	displayName := "Alice"
	rotateRefresh := false
	failInvalidGrant := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("cid:csec"))
			if r.Header.Get("Authorization") != wantAuth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "access-1",
					"refresh_token": "refresh-1",
					"expires_in":    3600,
				})
			case "refresh_token":
				if failInvalidGrant {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"error":             "invalid_grant",
						"error_description": "Refresh token revoked",
					})
					return
				}
				resp := map[string]any{
					"access_token": "access-2",
					"expires_in":   3600,
				}
				if rotateRefresh {
					resp["refresh_token"] = "refresh-2"
				}
				_ = json.NewEncoder(w).Encode(resp)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/me":
			if r.Header.Get("Authorization") != "Bearer access-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			resp := map[string]string{
				"id":           "sp-user-1",
				"display_name": displayName,
			}
			if includeProduct {
				resp["product"] = product
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newOAuthClient("cid", "csec", "http://127.0.0.1:8080/callback", srv.Client())
	c.tokenURL = srv.URL + "/token"
	c.meURL = srv.URL + "/me"

	ctx := context.Background()

	// /v1/me omitting `product` (Feb 2026 Development Mode behavior) succeeds.
	includeProduct = false
	displayName = "Alice"
	tok, err := c.ExchangeCode(ctx, "auth-code")
	if err != nil {
		t.Fatalf("ExchangeCode without product field error: %v", err)
	}
	if tok.AccessToken != "access-1" || tok.RefreshToken != "refresh-1" || tok.DisplayName != "Alice" || tok.SpotifyUserID != "sp-user-1" {
		t.Fatalf("unexpected UserTokens without product: %+v", tok)
	}

	// Non-premium `product` also succeeds during OAuth (Web Playback SDK enforces Premium via account_error).
	includeProduct = true
	product = "free"
	freeTok, err := c.ExchangeCode(ctx, "auth-code")
	if err != nil {
		t.Fatalf("ExchangeCode for non-premium product error: %v", err)
	}
	if freeTok.AccessToken != "access-1" || freeTok.RefreshToken != "refresh-1" || freeTok.DisplayName != "Alice" || freeTok.SpotifyUserID != "sp-user-1" {
		t.Fatalf("unexpected UserTokens for non-premium product: %+v", freeTok)
	}

	// Blank display_name falls back to SpotifyUserID.
	includeProduct = false
	displayName = "   "
	fallbackTok, err := c.ExchangeCode(ctx, "auth-code")
	if err != nil {
		t.Fatalf("ExchangeCode with blank display_name error: %v", err)
	}
	if fallbackTok.DisplayName != "sp-user-1" || fallbackTok.SpotifyUserID != "sp-user-1" {
		t.Fatalf("expected DisplayName fallback to sp-user-1, got %+v", fallbackTok)
	}

	// Refresh preserves existing refresh token when omitted.
	refreshed, err := c.RefreshToken(ctx, tok)
	if err != nil {
		t.Fatalf("RefreshToken error: %v", err)
	}
	if refreshed.AccessToken != "access-2" || refreshed.RefreshToken != "refresh-1" || refreshed.DisplayName != "Alice" || refreshed.SpotifyUserID != "sp-user-1" {
		t.Fatalf("unexpected refreshed tokens without rotation: %+v", refreshed)
	}

	// Refresh updates refresh token when rotated.
	rotateRefresh = true
	refreshed2, err := c.RefreshToken(ctx, refreshed)
	if err != nil {
		t.Fatalf("RefreshToken rotated error: %v", err)
	}
	if refreshed2.RefreshToken != "refresh-2" {
		t.Fatalf("expected rotated refresh-2, got %q", refreshed2.RefreshToken)
	}

	// invalid_grant maps to ErrAuthExpired.
	failInvalidGrant = true
	if _, err := c.RefreshToken(ctx, refreshed2); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on invalid_grant, got %v", err)
	}
}

func TestUserStoreAndTokenProvider(t *testing.T) {
	dataDir := t.TempDir()
	userID := "123456789012345678"

	// Initially unlinked.
	st, err := readLinkStatusFromDisk(dataDir, userID)
	if err != nil {
		t.Fatalf("readLinkStatusFromDisk error: %v", err)
	}
	if st.Linked {
		t.Fatalf("expected unlinked initially, got %+v", st)
	}

	// Save expired access token + refresh token, verify TokenProvider refreshes and persists.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-access",
			"refresh_token": "rotated-refresh",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	initial := &UserTokens{
		AccessToken:   "stale-access",
		RefreshToken:  "initial-refresh",
		ExpiresAt:     time.Now().Add(-5 * time.Minute),
		SpotifyUserID: "sp-id",
		DisplayName:   "Bob",
	}
	if err := saveUserTokens(dataDir, userID, initial); err != nil {
		t.Fatalf("saveUserTokens error: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dataDir, "users", userID, "oauth.json")); err != nil {
		t.Fatalf("expected oauth.json on disk: %v", err)
	}

	st, err = readLinkStatusFromDisk(dataDir, userID)
	if err != nil || !st.Linked || st.Username != "Bob" {
		t.Fatalf("unexpected LinkStatus after save: %+v err=%v", st, err)
	}

	c := newOAuthClient("cid", "csec", "http://127.0.0.1:8080/callback", srv.Client())
	c.tokenURL = srv.URL
	tp := NewTokenProvider(c, dataDir, userID)

	access, err := tp.AccessToken(context.Background())
	if err != nil {
		t.Fatalf("AccessToken error: %v", err)
	}
	if access != "fresh-access" {
		t.Fatalf("access = %q, want fresh-access", access)
	}
	if tp.Username() != "Bob" {
		t.Fatalf("Username() = %q, want Bob", tp.Username())
	}

	reloaded, err := loadUserTokens(dataDir, userID)
	if err != nil {
		t.Fatalf("loadUserTokens error: %v", err)
	}
	if reloaded.AccessToken != "fresh-access" || reloaded.RefreshToken != "rotated-refresh" {
		t.Fatalf("persisted tokens not updated: %+v", reloaded)
	}

	if err := deleteUserData(dataDir, userID); err != nil {
		t.Fatalf("deleteUserData error: %v", err)
	}
	st, err = readLinkStatusFromDisk(dataDir, userID)
	if err != nil || st.Linked {
		t.Fatalf("expected unlinked after deleteUserData, got %+v err=%v", st, err)
	}
}

func TestSaveUserTokens_ConcurrentWriters(t *testing.T) {
	dataDir := t.TempDir()
	userID := "987654321098765432"

	const workers = 4
	const iters = 50
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				tok := &UserTokens{
					AccessToken:   "access-token",
					RefreshToken:  "refresh-token",
					ExpiresAt:     time.Now().Add(time.Hour).UTC(),
					SpotifyUserID: "sp-user",
					DisplayName:   "ConcurrentUser",
				}
				if err := saveUserTokens(dataDir, userID, tok); err != nil {
					errCh <- err
					return
				}
				loaded, err := loadUserTokens(dataDir, userID)
				if err != nil {
					errCh <- err
					return
				}
				if loaded.RefreshToken != "refresh-token" {
					errCh <- errors.New("unexpected refresh token after concurrent save")
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent saveUserTokens/loadUserTokens failed: %v", err)
	}
}
