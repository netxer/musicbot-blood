package media

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestParseAndFormatNetscapeCookies(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	futureExp := "1999999999"
	pastExp := "1600000000"

	input := strings.Join([]string{
		"# Netscape HTTP Cookie File",
		"",
		".youtube.com\tTRUE\t/\tTRUE\t" + futureExp + "\tSID\tsid-val",
		"#HttpOnly_.youtube.com\tTRUE\t/\tTRUE\t" + futureExp + "\t__Secure-3PSID\tsec-sid",
		".youtube.com\tTRUE\t/\tTRUE\t" + futureExp + "\tSAPISID\tsapi-val",
		".google.com\tTRUE\t/\tTRUE\t0\tPREF\tsession-pref",
		".youtube.com\tTRUE\t/\tTRUE\t" + pastExp + "\tEXPIRED\told-val",
		".example.com\tTRUE\t/\tFALSE\t" + futureExp + "\tOTHER\tignored",
	}, "\n")

	cookies, err := parseNetscapeCookiesAt(strings.NewReader(input), now)
	if err != nil {
		t.Fatalf("parseNetscapeCookiesAt error: %v", err)
	}
	if len(cookies) != 4 {
		t.Fatalf("len(cookies) = %d, want 4 (%+v)", len(cookies), cookies)
	}
	if !cookies[1].HTTPOnly || cookies[1].Name != "__Secure-3PSID" {
		t.Fatalf("expected #HttpOnly_ cookie parsed with HTTPOnly=true, got %+v", cookies[1])
	}
	if !HasAuthenticatedYouTubeSession(cookies) {
		t.Fatalf("expected HasAuthenticatedYouTubeSession to be true")
	}

	// Round-trip through temp file and verify cleanup removes it.
	path, cleanup, err := WriteTempNetscapeCookiesFile(cookies)
	if err != nil {
		t.Fatalf("WriteTempNetscapeCookiesFile error: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat temp cookies file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("temp cookies file perm = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read temp cookies file: %v", err)
	}
	reparsed, err := parseNetscapeCookiesAt(strings.NewReader(string(raw)), now)
	if err != nil {
		t.Fatalf("reparse formatted cookies error: %v", err)
	}
	if len(reparsed) != 4 {
		t.Fatalf("reparsed len = %d, want 4", len(reparsed))
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected temp cookies file removed by cleanup, stat err=%v", err)
	}
}

func TestFormatCookieHeaderAndCDPCookieParams(t *testing.T) {
	cookies := []BrowserCookie{
		{Name: "SID", Value: "abc", Domain: ".youtube.com", Path: "/", Secure: true, HTTPOnly: true, SameSite: "lax"},
		{Name: "G_AUTH", Value: "xyz", Domain: ".google.com", Path: "/"},
	}
	hdr := FormatCookieHeader(cookies, "www.youtube.com")
	if hdr != "SID=abc" {
		t.Fatalf("FormatCookieHeader = %q, want %q", hdr, "SID=abc")
	}
	cdp := ToCDPCookieParams(cookies)
	if len(cdp) != 2 || cdp[0]["sameSite"] != "Lax" {
		t.Fatalf("unexpected CDP params: %+v", cdp)
	}
}
