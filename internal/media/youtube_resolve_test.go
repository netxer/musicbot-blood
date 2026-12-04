package media

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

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

func TestYouTubeResolver_OEmbedPrimaryWatchFallbackAndPlaylist(t *testing.T) {
	var watchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oembed":
			target := r.URL.Query().Get("url")
			if target == "https://www.youtube.com/watch?v=watchFallback1" {
				http.Error(w, "unavailable", http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"title":"OEmbed Song","author_name":"OEmbed Artist","thumbnail_url":"https://img/oe.jpg"}`))
		case "/watch":
			watchCalls.Add(1)
			v := r.URL.Query().Get("v")
			if v == "bothFail12345" {
				_, _ = w.Write([]byte(`<html><body>consent page</body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><script>var ytInitialPlayerResponse = {"videoDetails":{"videoId":"watchFallback1","title":"Test {Braces} Song","author":"Test Channel","lengthSeconds":"215","thumbnail":{"thumbnails":[{"url":"https://img/small.jpg","width":120,"height":90},{"url":"https://img/hd.jpg","width":1280,"height":720}]}}};</script></html>`))
		case "/playlist":
			if !strings.Contains(r.Header.Get("Cookie"), "CONSENT=YES") || !strings.Contains(r.Header.Get("Cookie"), "SOCS=CAI") {
				http.Error(w, "missing static consent cookies", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`<html><script>var ytInitialData = {"contents":{"items":[{"playlistVideoRenderer":{"videoId":"vid00000001","title":{"runs":[{"text":"Track One"}]},"shortBylineText":{"runs":[{"text":"Artist 1"}]},"lengthSeconds":"120","isPlayable":true}},{"playlistVideoRenderer":{"videoId":"vid00000002","title":{"runs":[{"text":"[Deleted video]"}]},"isPlayable":false}},{"playlistVideoRenderer":{"videoId":"vid00000003","title":{"runs":[{"text":"Track Two"}]},"shortBylineText":{"runs":[{"text":"Artist 2"}]},"lengthSeconds":"180","isPlayable":true}}]}};</script></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	yr := NewYouTubeResolver()
	yr.HTTPClient = srv.Client()
	yr.BaseURL = srv.URL

	ctx := context.Background()

	// oEmbed succeeds first and avoids hitting /watch.
	oe, err := yr.ResolveTrack(ctx, "https://youtu.be/dQw4w9WgXcQ")
	if err != nil {
		t.Fatalf("ResolveTrack(oembed primary) error: %v", err)
	}
	if oe.Title != "OEmbed Song" || oe.Artist != "OEmbed Artist" || oe.ThumbnailURL != "https://img/oe.jpg" || oe.URL != "https://www.youtube.com/watch?v=dQw4w9WgXcQ" {
		t.Fatalf("unexpected oembed track: %+v", oe)
	}
	if watchCalls.Load() != 0 {
		t.Fatalf("expected /watch not to be called when oEmbed succeeds, got %d calls", watchCalls.Load())
	}

	// When oEmbed returns non-200, ResolveTrack falls back to /watch HTML parsing.
	tr, err := yr.ResolveTrack(ctx, "https://www.youtube.com/watch?v=watchFallback1")
	if err != nil {
		t.Fatalf("ResolveTrack(watch fallback) error: %v", err)
	}
	if tr.Title != "Test {Braces} Song" || tr.Artist != "Test Channel" || tr.DurationMs != 215000 || tr.ThumbnailURL != "https://img/hd.jpg" {
		t.Fatalf("unexpected watch fallback track: %+v", tr)
	}
	if watchCalls.Load() != 1 {
		t.Fatalf("expected 1 /watch fallback call, got %d", watchCalls.Load())
	}

	// Playlist metadata extraction works without cookies.
	pl, err := yr.ResolvePlaylist(ctx, "https://www.youtube.com/playlist?list=PLtest", 50)
	if err != nil {
		t.Fatalf("ResolvePlaylist error: %v", err)
	}
	if len(pl) != 2 || pl[0].Title != "Track One" || pl[1].Title != "Track Two" {
		t.Fatalf("unexpected playlist tracks: %+v", pl)
	}
}

func TestCleanYouTubeMetadata(t *testing.T) {
	tests := []struct {
		name         string
		rawTitle     string
		rawArtist    string
		wantTitle    string
		wantArtist   string
		wantPrimary  string
		wantFallback string
	}{
		{
			name:         "topic channel and official audio stripped",
			rawTitle:     "One More Time (Official Audio)",
			rawArtist:    "Daft Punk - Topic",
			wantTitle:    "One More Time",
			wantArtist:   "Daft Punk",
			wantPrimary:  "One More Time Daft Punk",
			wantFallback: "One More Time",
		},
		{
			name:         "artist dash song overrides VEVO uploader",
			rawTitle:     "Rick Astley - Never Gonna Give You Up (Official Video) [4K Remaster]",
			rawArtist:    "RickAstleyVEVO",
			wantTitle:    "Never Gonna Give You Up",
			wantArtist:   "Rick Astley",
			wantPrimary:  "Rick Astley Never Gonna Give You Up",
			wantFallback: "Never Gonna Give You Up",
		},
		{
			name:         "en-dash and em-dash separators supported",
			rawTitle:     "Daft Punk \u2013 Instant Crush [Official Music Video]",
			rawArtist:    "Lyrics Channel",
			wantTitle:    "Instant Crush",
			wantArtist:   "Daft Punk",
			wantPrimary:  "Daft Punk Instant Crush",
			wantFallback: "Instant Crush",
		},
		{
			name:         "em-dash separator supported",
			rawTitle:     "M83 \u2014 Midnight City (Official Video) [HD]",
			rawArtist:    "M83Official",
			wantTitle:    "Midnight City",
			wantArtist:   "M83",
			wantPrimary:  "M83 Midnight City",
			wantFallback: "Midnight City",
		},
		{
			name:         "preserves remix acoustic live and feat qualifiers",
			rawTitle:     "Artist Name - Track Title (feat. Guest) (Acoustic) [Remix] (Official Lyric Video) [Lyrics] (HQ)",
			rawArtist:    "Uploader",
			wantTitle:    "Track Title (feat. Guest) (Acoustic) [Remix]",
			wantArtist:   "Artist Name",
			wantPrimary:  "Artist Name Track Title (feat. Guest) (Acoustic) [Remix]",
			wantFallback: "Track Title (feat. Guest) (Acoustic) [Remix]",
		},
		{
			name:         "strips MV M/V visualizer and 4K tags while keeping Live",
			rawTitle:     "Artist - Song (Live) (M/V) [MV] (Official Visualizer) (4K)",
			rawArtist:    "Channel",
			wantTitle:    "Song (Live)",
			wantArtist:   "Artist",
			wantPrimary:  "Artist Song (Live)",
			wantFallback: "Song (Live)",
		},
		{
			name:         "drops generic VEVO and Official suffixes without separator",
			rawTitle:     "  Blank   Space  (Official Music Video) ",
			rawArtist:    "  Taylor Swift VEVO ",
			wantTitle:    "Blank Space",
			wantArtist:   "Taylor Swift",
			wantPrimary:  "Blank Space Taylor Swift",
			wantFallback: "Blank Space",
		},
		{
			name:         "topic channel keeps artist and does not split dash in title",
			rawTitle:     "Bohemian Rhapsody - Remastered 2011",
			rawArtist:    "Queen - Topic",
			wantTitle:    "Bohemian Rhapsody - Remastered 2011",
			wantArtist:   "Queen",
			wantPrimary:  "Bohemian Rhapsody - Remastered 2011 Queen",
			wantFallback: "Bohemian Rhapsody - Remastered 2011",
		},
		{
			name:         "drops official channel suffix and avoids duplicate artist in primaryQuery",
			rawTitle:     "Daft Punk Around the World (HD)",
			rawArtist:    "Daft Punk Official",
			wantTitle:    "Daft Punk Around the World",
			wantArtist:   "Daft Punk",
			wantPrimary:  "Daft Punk Around the World",
			wantFallback: "Daft Punk Around the World",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTitle, gotArtist, gotPrimary, gotFallback := CleanYouTubeMetadata(tc.rawTitle, tc.rawArtist)
			if gotTitle != tc.wantTitle || gotArtist != tc.wantArtist || gotPrimary != tc.wantPrimary || gotFallback != tc.wantFallback {
				t.Fatalf("CleanYouTubeMetadata(%q, %q) =\n  title:    %q (want %q)\n  artist:   %q (want %q)\n  primary:  %q (want %q)\n  fallback: %q (want %q)",
					tc.rawTitle, tc.rawArtist,
					gotTitle, tc.wantTitle,
					gotArtist, tc.wantArtist,
					gotPrimary, tc.wantPrimary,
					gotFallback, tc.wantFallback)
			}
		})
	}
}
