package media

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeCookieLookup struct {
	owner   string
	cookies []BrowserCookie
	updated time.Time
	gotIDs  []string
}

func (f *fakeCookieLookup) LoadUserYouTubeCookies(_ context.Context, userIDs ...string) (string, []BrowserCookie, time.Time, error) {
	f.gotIDs = append([]string(nil), userIDs...)
	return f.owner, f.cookies, f.updated, nil
}

func TestExtractYouTubeVideoID(t *testing.T) {
	cases := []struct {
		raw    string
		wantID string
		wantOK bool
	}{
		{"https://www.youtube.com/watch?v=aCz8mXA524o", "aCz8mXA524o", true},
		{"https://youtu.be/dQw4w9WgXcQ?t=42", "dQw4w9WgXcQ", true},
		{"https://music.youtube.com/watch?v=dQw4w9WgXcQ&list=RD123", "dQw4w9WgXcQ", true},
		{"https://www.youtube.com/shorts/abcDEF12345", "abcDEF12345", true},
		{"https://www.youtube.com/live/xyz98765432", "xyz98765432", true},
		{"https://www.youtube.com/playlist?list=PL1234", "", false},
		{"https://soundcloud.com/artist/track", "", false},
	}
	for _, tc := range cases {
		id, ok := ExtractYouTubeVideoID(tc.raw)
		if ok != tc.wantOK || id != tc.wantID {
			t.Fatalf("ExtractYouTubeVideoID(%q) = (%q, %v), want (%q, %v)", tc.raw, id, ok, tc.wantID, tc.wantOK)
		}
	}
}

func TestYouTubeResolver_WatchSearchPlaylistAndOEmbedFallback(t *testing.T) {
	var seenCookieHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCookieHeader = r.Header.Get("Cookie")
		switch r.URL.Path {
		case "/watch":
			v := r.URL.Query().Get("v")
			if v == "oembedOnly1" {
				_, _ = w.Write([]byte(`<html><body>consent page</body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><script>var ytInitialPlayerResponse = {"videoDetails":{"videoId":"aCz8mXA524o","title":"Test {Braces} Song","author":"Test Channel","lengthSeconds":"215","thumbnail":{"thumbnails":[{"url":"https://img/small.jpg","width":120,"height":90},{"url":"https://img/hd.jpg","width":1280,"height":720}]}}};</script></html>`))
		case "/oembed":
			_, _ = w.Write([]byte(`{"title":"OEmbed Song","author_name":"OEmbed Artist","thumbnail_url":"https://img/oe.jpg"}`))
		case "/results":
			_, _ = w.Write([]byte(`<html><script>var ytInitialData = {"contents":{"twoColumnSearchResultsRenderer":{"primaryContents":{"sectionListRenderer":{"contents":[{"itemSectionRenderer":{"contents":[{"videoRenderer":{"videoId":"dQw4w9WgXcQ","title":{"runs":[{"text":"Never Gonna Give You Up"}]},"ownerText":{"runs":[{"text":"Rick Astley"}]},"lengthText":{"simpleText":"3:33"},"thumbnail":{"thumbnails":[{"url":"https://img/rick.jpg","width":480,"height":360}]}}}]}}]}}}}};</script></html>`))
		case "/playlist":
			_, _ = w.Write([]byte(`<html><script>var ytInitialData = {"contents":{"items":[{"playlistVideoRenderer":{"videoId":"vid00000001","title":{"runs":[{"text":"Track One"}]},"shortBylineText":{"runs":[{"text":"Artist 1"}]},"lengthSeconds":"120","isPlayable":true}},{"playlistVideoRenderer":{"videoId":"vid00000002","title":{"runs":[{"text":"[Deleted video]"}]},"isPlayable":false}},{"playlistVideoRenderer":{"videoId":"vid00000003","title":{"runs":[{"text":"Track Two"}]},"shortBylineText":{"runs":[{"text":"Artist 2"}]},"lengthSeconds":"180","isPlayable":true}}]}};</script></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	lookup := &fakeCookieLookup{
		owner: "u1",
		cookies: []BrowserCookie{
			{Name: "SID", Value: "user-sid", Domain: ".youtube.com", Path: "/"},
		},
	}
	yr := &YouTubeResolver{
		HTTPClient:   srv.Client(),
		BaseURL:      srv.URL,
		CookieLookup: lookup,
	}

	ctx := context.Background()
	tr, err := yr.ResolveTrack(ctx, "https://www.youtube.com/watch?v=aCz8mXA524o", "u1")
	if err != nil {
		t.Fatalf("ResolveTrack error: %v", err)
	}
	if tr.Title != "Test {Braces} Song" || tr.Artist != "Test Channel" || tr.DurationMs != 215000 || tr.ThumbnailURL != "https://img/hd.jpg" {
		t.Fatalf("unexpected track: %+v", tr)
	}
	if !strings.Contains(seenCookieHeader, "SID=user-sid") {
		t.Fatalf("expected user SID cookie header, got %q", seenCookieHeader)
	}

	oe, err := yr.ResolveTrack(ctx, "https://youtu.be/oembedOnly1")
	if err != nil {
		t.Fatalf("ResolveTrack(oembed fallback) error: %v", err)
	}
	if oe.Title != "OEmbed Song" || oe.Artist != "OEmbed Artist" || oe.DurationMs != 0 {
		t.Fatalf("unexpected oembed track: %+v", oe)
	}

	sr, err := yr.ResolveSearch(ctx, "ytsearch1:rick astley")
	if err != nil {
		t.Fatalf("ResolveSearch error: %v", err)
	}
	if sr.URL != "https://www.youtube.com/watch?v=dQw4w9WgXcQ" || sr.DurationMs != 213000 || sr.Artist != "Rick Astley" {
		t.Fatalf("unexpected search result: %+v", sr)
	}

	pl, err := yr.ResolvePlaylist(ctx, "https://www.youtube.com/playlist?list=PLtest", 50)
	if err != nil {
		t.Fatalf("ResolvePlaylist error: %v", err)
	}
	if len(pl) != 2 || pl[0].Title != "Track One" || pl[1].Title != "Track Two" {
		t.Fatalf("unexpected playlist tracks: %+v", pl)
	}
}
