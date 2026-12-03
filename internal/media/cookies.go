package media

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// BrowserCookie represents a single browser cookie stored in SQLite (as JSON),
// injected into Chrome via CDP Network.setCookies, sent in HTTP requests,
// or materialized into an ephemeral Netscape cookies.txt for yt-dlp.
type BrowserCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	SameSite string  `json:"sameSite,omitempty"`
}

// CookieLookup resolves the first available linked user's YouTube cookies from storage.
type CookieLookup interface {
	LoadUserYouTubeCookies(ctx context.Context, userIDs ...string) (ownerID string, cookies []BrowserCookie, updatedAt time.Time, err error)
}

// YouTubeCookieStore persists per-user YouTube cookies in SQLite.
type YouTubeCookieStore interface {
	CookieLookup
	SaveUserYouTubeCookies(ctx context.Context, discordUserID, accountLabel string, cookies []BrowserCookie, updatedAt time.Time) error
	DeleteUserYouTubeCookies(ctx context.Context, discordUserID string) error
	UserYouTubeLinkStatus(ctx context.Context, discordUserID string) (linked bool, accountLabel string, updatedAt time.Time, err error)
}

// MarshalCookiesJSON serializes cookies to compact JSON for SQLite storage.
func MarshalCookiesJSON(cookies []BrowserCookie) (string, error) {
	data, err := json.Marshal(cookies)
	if err != nil {
		return "", fmt.Errorf("marshal youtube cookies: %w", err)
	}
	return string(data), nil
}

// UnmarshalCookiesJSON deserializes cookies stored in SQLite JSON format.
func UnmarshalCookiesJSON(raw string) ([]BrowserCookie, error) {
	var cookies []BrowserCookie
	if err := json.Unmarshal([]byte(raw), &cookies); err != nil {
		return nil, fmt.Errorf("unmarshal youtube cookies: %w", err)
	}
	return cookies, nil
}

// IsYouTubeCookieDomain reports whether domain belongs to YouTube or Google auth domains.
func IsYouTubeCookieDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	d = strings.TrimPrefix(d, ".")
	switch {
	case d == "youtube.com" || strings.HasSuffix(d, ".youtube.com"):
		return true
	case d == "google.com" || strings.HasSuffix(d, ".google.com"):
		return true
	case d == "youtu.be" || strings.HasSuffix(d, ".youtu.be"):
		return true
	default:
		return false
	}
}

// FilterYouTubeCookies filters cookies down to valid, non-expired YouTube/Google cookies.
func FilterYouTubeCookies(cookies []BrowserCookie, now time.Time) []BrowserCookie {
	if now.IsZero() {
		now = time.Now()
	}
	nowUnix := float64(now.Unix())
	out := make([]BrowserCookie, 0, len(cookies))
	for _, c := range cookies {
		c.Name = strings.TrimSpace(c.Name)
		c.Domain = strings.TrimSpace(c.Domain)
		c.Path = strings.TrimSpace(c.Path)
		if c.Path == "" {
			c.Path = "/"
		}
		if c.Name == "" || c.Domain == "" {
			continue
		}
		if !IsYouTubeCookieDomain(c.Domain) {
			continue
		}
		// Expires <= 0 denotes a session cookie; Expires > 0 is Unix epoch seconds.
		if c.Expires > 0 && c.Expires < nowUnix {
			continue
		}
		out = append(out, c)
	}
	return out
}

// HasAuthenticatedYouTubeSession reports whether cookies contain the core signed-in
// Google/YouTube session markers (SID / __Secure-3PSID and SAPISID / __Secure-3PAPISID).
func HasAuthenticatedYouTubeSession(cookies []BrowserCookie) bool {
	var hasSID, hasSAPISID bool
	for _, c := range cookies {
		if !IsYouTubeCookieDomain(c.Domain) || strings.TrimSpace(c.Value) == "" {
			continue
		}
		switch strings.TrimSpace(c.Name) {
		case "SID", "__Secure-3PSID", "__Secure-1PSID":
			hasSID = true
		case "SAPISID", "__Secure-3PAPISID", "__Secure-1PAPISID", "LOGIN_INFO":
			hasSAPISID = true
		}
	}
	return hasSID && hasSAPISID
}

// BaselineYouTubeConsentCookies returns lightweight consent cookies that prevent
// YouTube consent interstitials on headless HTTP/Chrome sessions when anonymous.
func BaselineYouTubeConsentCookies() []BrowserCookie {
	exp := float64(time.Now().Add(365 * 24 * time.Hour).Unix())
	return []BrowserCookie{
		{
			Name:     "CONSENT",
			Value:    "PENDING+987",
			Domain:   ".youtube.com",
			Path:     "/",
			Expires:  exp,
			Secure:   true,
			SameSite: "Lax",
		},
		{
			Name:     "SOCS",
			Value:    "CAESEwgDEgk0ODE3Nzk3MjQaAmVuIAEaBgiA_LyaBg",
			Domain:   ".youtube.com",
			Path:     "/",
			Expires:  exp,
			Secure:   true,
			SameSite: "Lax",
		},
	}
}

// ParseNetscapeCookies parses a Netscape HTTP Cookie File (including #HttpOnly_ lines)
// and returns non-expired YouTube/Google cookies.
func ParseNetscapeCookies(r io.Reader) ([]BrowserCookie, error) {
	return parseNetscapeCookiesAt(r, time.Now())
}

func parseNetscapeCookiesAt(r io.Reader, now time.Time) ([]BrowserCookie, error) {
	scanner := bufio.NewScanner(r)
	// Allow long cookie values (up to 1 MiB per line).
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var parsed []BrowserCookie
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r\n")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		httpOnly := false
		if strings.HasPrefix(trimmed, "#HttpOnly_") {
			httpOnly = true
			line = strings.TrimPrefix(trimmed, "#HttpOnly_")
		} else if strings.HasPrefix(trimmed, "#") {
			continue
		}

		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			continue
		}
		domain := strings.TrimSpace(fields[0])
		path := strings.TrimSpace(fields[2])
		if path == "" {
			path = "/"
		}
		secure := strings.EqualFold(strings.TrimSpace(fields[3]), "TRUE")
		var expires float64
		if expStr := strings.TrimSpace(fields[4]); expStr != "" {
			if v, err := strconv.ParseFloat(expStr, 64); err == nil {
				expires = v
			}
		}
		name := strings.TrimSpace(fields[5])
		value := fields[6]
		if len(fields) > 7 {
			value = strings.Join(fields[6:], "\t")
		}
		if domain == "" || name == "" {
			continue
		}
		parsed = append(parsed, BrowserCookie{
			Name:     name,
			Value:    value,
			Domain:   domain,
			Path:     path,
			Expires:  expires,
			HTTPOnly: httpOnly,
			Secure:   secure,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read cookies file: %w", err)
	}

	filtered := FilterYouTubeCookies(parsed, now)
	if len(filtered) == 0 {
		return nil, fmt.Errorf("no valid non-expired YouTube/Google cookies found")
	}
	return filtered, nil
}

// FormatNetscapeCookies serializes cookies into standard Netscape cookies.txt format
// compatible with yt-dlp's MozillaCookieJar parser.
func FormatNetscapeCookies(cookies []BrowserCookie) string {
	var b strings.Builder
	b.WriteString("# Netscape HTTP Cookie File\n")
	b.WriteString("# Generated dynamically by musicbot\n\n")
	for _, c := range cookies {
		name := sanitizeCookieLineToken(c.Name)
		value := sanitizeCookieLineToken(c.Value)
		domain := sanitizeCookieLineToken(c.Domain)
		path := sanitizeCookieLineToken(c.Path)
		if path == "" {
			path = "/"
		}
		if name == "" || domain == "" {
			continue
		}
		includeSubdomains := "FALSE"
		if strings.HasPrefix(domain, ".") {
			includeSubdomains = "TRUE"
		}
		secure := "FALSE"
		if c.Secure {
			secure = "TRUE"
		}
		exp := int64(c.Expires)
		if exp < 0 {
			exp = 0
		}
		if c.HTTPOnly {
			b.WriteString("#HttpOnly_")
		}
		b.WriteString(domain)
		b.WriteByte('\t')
		b.WriteString(includeSubdomains)
		b.WriteByte('\t')
		b.WriteString(path)
		b.WriteByte('\t')
		b.WriteString(secure)
		b.WriteByte('\t')
		b.WriteString(strconv.FormatInt(exp, 10))
		b.WriteByte('\t')
		b.WriteString(name)
		b.WriteByte('\t')
		b.WriteString(value)
		b.WriteByte('\n')
	}
	return b.String()
}

func sanitizeCookieLineToken(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\t", "")
	return strings.TrimSpace(s)
}

// WriteTempNetscapeCookiesFile materializes cookies into a short-lived 0600 temp file
// for a single yt-dlp invocation. Callers MUST invoke cleanup() when finished.
func WriteTempNetscapeCookiesFile(cookies []BrowserCookie) (path string, cleanup func(), err error) {
	if len(cookies) == 0 {
		return "", func() {}, nil
	}
	f, err := os.CreateTemp("", "musicbot-yt-cookies-*.txt")
	if err != nil {
		return "", func() {}, fmt.Errorf("create temp cookies file: %w", err)
	}
	p := f.Name()
	cleanupFn := func() {
		_ = os.Remove(p)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanupFn()
		return "", func() {}, fmt.Errorf("chmod temp cookies file: %w", err)
	}
	if _, err := io.WriteString(f, FormatNetscapeCookies(cookies)); err != nil {
		_ = f.Close()
		cleanupFn()
		return "", func() {}, fmt.Errorf("write temp cookies file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanupFn()
		return "", func() {}, fmt.Errorf("close temp cookies file: %w", err)
	}
	return p, cleanupFn, nil
}

// FormatCookieHeader builds an HTTP Cookie header value for requests to targetHost.
func FormatCookieHeader(cookies []BrowserCookie, targetHost string) string {
	host := strings.ToLower(strings.TrimSpace(targetHost))
	if host == "" || len(cookies) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(cookies))
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if !cookieDomainMatchesHost(c.Domain, host) {
			continue
		}
		name := sanitizeCookieLineToken(c.Name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		parts = append(parts, name+"="+sanitizeCookieLineToken(c.Value))
	}
	return strings.Join(parts, "; ")
}

func cookieDomainMatchesHost(domain, host string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	h := strings.ToLower(strings.TrimSpace(host))
	if d == "" || h == "" {
		return false
	}
	if strings.HasPrefix(d, ".") {
		trimmed := strings.TrimPrefix(d, ".")
		return h == trimmed || strings.HasSuffix(h, d)
	}
	return h == d
}

// ToCDPCookieParams converts BrowserCookie entries into CDP Network.setCookies parameter maps.
func ToCDPCookieParams(cookies []BrowserCookie) []map[string]any {
	out := make([]map[string]any, 0, len(cookies))
	for _, c := range cookies {
		name := strings.TrimSpace(c.Name)
		domain := strings.TrimSpace(c.Domain)
		if name == "" || domain == "" {
			continue
		}
		path := strings.TrimSpace(c.Path)
		if path == "" {
			path = "/"
		}
		entry := map[string]any{
			"name":     name,
			"value":    c.Value,
			"domain":   domain,
			"path":     path,
			"secure":   c.Secure,
			"httpOnly": c.HTTPOnly,
		}
		if c.Expires > 0 {
			entry["expires"] = c.Expires
		}
		switch strings.ToLower(strings.TrimSpace(c.SameSite)) {
		case "strict":
			entry["sameSite"] = "Strict"
		case "lax":
			entry["sameSite"] = "Lax"
		case "none":
			entry["sameSite"] = "None"
		}
		out = append(out, entry)
	}
	return out
}

// DedupeNonEmptyStrings preserves order while removing blanks and duplicates.
func DedupeNonEmptyStrings(items ...string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
