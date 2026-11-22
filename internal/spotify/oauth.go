package spotify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	spotifyAuthorizeURL = "https://accounts.spotify.com/authorize"
	spotifyTokenURL     = "https://accounts.spotify.com/api/token"
	spotifyMeURL        = "https://api.spotify.com/v1/me"
	spotifyOAuthScopes  = "streaming user-read-email user-read-private user-read-playback-state user-modify-playback-state"

	tokenRefreshMargin = 60 * time.Second
)

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	TokenType        string `json:"token_type"`
	Scope            string `json:"scope"`
	ExpiresIn        int    `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

type spotifyProfile struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type oauthClient struct {
	httpClient   *http.Client
	authorizeURL string
	tokenURL     string
	meURL        string
	clientID     string
	clientSecret string
	redirectURI  string
}

func newOAuthClient(clientID, clientSecret, redirectURI string, httpClient *http.Client) *oauthClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &oauthClient{
		httpClient:   httpClient,
		authorizeURL: spotifyAuthorizeURL,
		tokenURL:     spotifyTokenURL,
		meURL:        spotifyMeURL,
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURI:  redirectURI,
	}
}

// AuthorizeURL builds the Spotify OAuth2 authorization URL for a user /link flow.
func (c *oauthClient) AuthorizeURL(state string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", c.redirectURI)
	q.Set("scope", spotifyOAuthScopes)
	q.Set("state", state)
	q.Set("show_dialog", "true")
	return c.authorizeURL + "?" + q.Encode()
}

// ExchangeCode exchanges an authorization code for tokens and fetches the user's Spotify profile.
// Spotify Premium eligibility is not checked here because Spotify's Feb 2026 Development Mode
// Web API update omits `product` from GET /v1/me; the Web Playback SDK enforces Premium
// authoritatively at playback time via `account_error`.
func (c *oauthClient) ExchangeCode(ctx context.Context, code string) (*UserTokens, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.redirectURI)

	tokResp, err := c.postTokenForm(ctx, form)
	if err != nil {
		return nil, err
	}
	if tokResp.RefreshToken == "" {
		return nil, fmt.Errorf("spotify token response missing refresh_token")
	}

	profile, err := c.fetchProfile(ctx, tokResp.AccessToken)
	if err != nil {
		return nil, err
	}

	displayName := strings.TrimSpace(profile.DisplayName)
	if displayName == "" {
		displayName = profile.ID
	}

	return &UserTokens{
		AccessToken:   tokResp.AccessToken,
		RefreshToken:  tokResp.RefreshToken,
		ExpiresAt:     tokenExpiry(tokResp.ExpiresIn),
		SpotifyUserID: profile.ID,
		DisplayName:   displayName,
	}, nil
}

// RefreshToken exchanges a persisted refresh token for a fresh short-lived access token.
func (c *oauthClient) RefreshToken(ctx context.Context, current *UserTokens) (*UserTokens, error) {
	if current == nil || current.RefreshToken == "" {
		return nil, ErrAuthExpired
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", current.RefreshToken)

	tokResp, err := c.postTokenForm(ctx, form)
	if err != nil {
		return nil, err
	}

	nextRefresh := tokResp.RefreshToken
	if nextRefresh == "" {
		nextRefresh = current.RefreshToken
	}

	return &UserTokens{
		AccessToken:   tokResp.AccessToken,
		RefreshToken:  nextRefresh,
		ExpiresAt:     tokenExpiry(tokResp.ExpiresIn),
		SpotifyUserID: current.SpotifyUserID,
		DisplayName:   current.DisplayName,
	}, nil
}

func (c *oauthClient) postTokenForm(ctx context.Context, form url.Values) (*oauthTokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build spotify token request: %w", err)
	}
	basic := base64.StdEncoding.EncodeToString([]byte(c.clientID + ":" + c.clientSecret))
	req.Header.Set("Authorization", "Basic "+basic)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("spotify token request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read spotify token response: %w", err)
	}

	var parsed oauthTokenResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode != http.StatusOK {
		if parsed.Error == "invalid_grant" {
			desc := parsed.ErrorDescription
			if desc == "" {
				desc = "refresh token expired or revoked"
			}
			return nil, fmt.Errorf("%w: %s", ErrAuthExpired, desc)
		}
		if parsed.Error != "" {
			return nil, fmt.Errorf("spotify oauth error %q: %s (HTTP %d)", parsed.Error, parsed.ErrorDescription, resp.StatusCode)
		}
		return nil, fmt.Errorf("spotify token endpoint returned HTTP %d", resp.StatusCode)
	}
	if parsed.AccessToken == "" {
		return nil, fmt.Errorf("spotify token response missing access_token")
	}
	return &parsed, nil
}

func (c *oauthClient) fetchProfile(ctx context.Context, accessToken string) (*spotifyProfile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.meURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build spotify profile request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch spotify profile: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read spotify profile response: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrAuthExpired
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("spotify /v1/me returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var profile spotifyProfile
	if err := json.Unmarshal(body, &profile); err != nil {
		return nil, fmt.Errorf("parse spotify profile: %w", err)
	}
	return &profile, nil
}

func tokenExpiry(expiresIn int) time.Time {
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return time.Now().Add(time.Duration(expiresIn) * time.Second)
}

// TokenProvider manages thread-safe access token retrieval and automatic refresh for one user.
type TokenProvider struct {
	mu      sync.Mutex
	oauth   *oauthClient
	dataDir string
	userID  string
	cached  *UserTokens
}

// NewTokenProvider constructs a TokenProvider backed by on-disk user OAuth tokens.
func NewTokenProvider(oauth *oauthClient, dataDir, userID string) *TokenProvider {
	return &TokenProvider{
		oauth:   oauth,
		dataDir: dataDir,
		userID:  userID,
	}
}

// AccessToken returns a valid Spotify OAuth access token, refreshing and persisting it if near expiry.
func (p *TokenProvider) AccessToken(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureLoadedLocked(); err != nil {
		return "", err
	}
	if p.cached.AccessToken != "" && time.Until(p.cached.ExpiresAt) > tokenRefreshMargin {
		return p.cached.AccessToken, nil
	}

	updated, err := p.oauth.RefreshToken(ctx, p.cached)
	if err != nil {
		return "", err
	}
	if err := saveUserTokens(p.dataDir, p.userID, updated); err != nil {
		return "", err
	}
	p.cached = updated
	return updated.AccessToken, nil
}

// Username returns the cached Spotify display name or user ID for this user.
func (p *TokenProvider) Username() string {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureLoadedLocked(); err != nil {
		return ""
	}
	if p.cached.DisplayName != "" {
		return p.cached.DisplayName
	}
	return p.cached.SpotifyUserID
}

// Invalidate forces the next AccessToken call to refresh using the persisted refresh token.
func (p *TokenProvider) Invalidate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cached != nil {
		p.cached.AccessToken = ""
		p.cached.ExpiresAt = time.Time{}
	}
}

func (p *TokenProvider) ensureLoadedLocked() error {
	if p.cached != nil {
		return nil
	}
	tok, err := loadUserTokens(p.dataDir, p.userID)
	if err != nil {
		return err
	}
	p.cached = tok
	return nil
}
