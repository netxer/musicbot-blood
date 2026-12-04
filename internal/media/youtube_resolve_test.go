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

func TestYouTubeResolver_ResolveVideoTracks_MultiSongAndFilters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			switch r.URL.Query().Get("v") {
			case "OB6X1AZgyWo":
				// Full album modeled on OB6X1AZgyWo with duplicated chapterRenderer entries across panels.
				_, _ = w.Write([]byte(`<html><script>var ytInitialPlayerResponse = {"videoDetails":{"videoId":"OB6X1AZgyWo","title":"Infected Mushroom - Converting Vegetarians [Full Album] *Official Version*","author":"Psychedelic Universe","lengthSeconds":"9194","thumbnail":{"thumbnails":[{"url":"https://img/im.jpg","width":480,"height":360}]}}};</script><script>var ytInitialData = {"panels":[{"chapterRenderer":{"title":{"simpleText":"1. Infected Mushroom - Albibeno"},"timeRangeStartMillis":0}},{"chapterRenderer":{"title":{"simpleText":"2. Infected Mushroom - Hush Mail"},"timeRangeStartMillis":421000}},{"chapterRenderer":{"title":{"simpleText":"1. Infected Mushroom - Converting Vegetarians"},"timeRangeStartMillis":4559000}},{"chapterRenderer":{"title":{"simpleText":"13. Infected Mushroom - Elevation"},"timeRangeStartMillis":8877000}}],"dup":[{"chapterRenderer":{"title":{"simpleText":"1. Infected Mushroom - Albibeno"},"timeRangeStartMillis":"0"}}]};</script></html>`))
			case "albumNoArt1":
				// Full album where chapters only list song names; artist inferred from video title.
				_, _ = w.Write([]byte(`<html><script>var ytInitialPlayerResponse = {"videoDetails":{"videoId":"albumNoArt1","title":"Pink Floyd - The Dark Side of the Moon [Full Album]","author":"Classic Rock Archives","lengthSeconds":"2580"}};</script><script>var ytInitialData = {"chapters":[{"chapterRenderer":{"title":{"simpleText":"1. Speak to Me / Breathe"},"timeRangeStartMillis":0}},{"chapterRenderer":{"title":{"simpleText":"2. On the Run"},"timeRangeStartMillis":240000}},{"chapterRenderer":{"title":{"simpleText":"3. Time"},"timeRangeStartMillis":460000}}]};</script></html>`))
			case "descOnly123":
				// No chapterRenderer; description tracklist fallback (start and end timestamp formats).
				_, _ = w.Write([]byte(`<html><script>var ytInitialPlayerResponse = {"videoDetails":{"videoId":"descOnly123","title":"Best Synthwave Compilation","author":"Synth Channel","lengthSeconds":"900","shortDescription":"Tracklist:\n0:00 Kavinsky - Nightcall\n1. Timecop1983 - On the Run 4:15\n08:30 The Midnight - Sunset"}};</script><script>var ytInitialData = {};</script></html>`))
			case "singleSong1":
				// Single 3.5-minute song with song-structure chapters -> must NOT expand.
				_, _ = w.Write([]byte(`<html><script>var ytInitialPlayerResponse = {"videoDetails":{"videoId":"singleSong1","title":"Cool Artist - Cool Track (Official Video)","author":"Cool Artist","lengthSeconds":"210"}};</script><script>var ytInitialData = {"chapters":[{"chapterRenderer":{"title":{"simpleText":"0:00 Intro"},"timeRangeStartMillis":0}},{"chapterRenderer":{"title":{"simpleText":"Verse 1"},"timeRangeStartMillis":30000}},{"chapterRenderer":{"title":{"simpleText":"Chorus"},"timeRangeStartMillis":70000}},{"chapterRenderer":{"title":{"simpleText":"Outro"},"timeRangeStartMillis":165000}}]};</script></html>`))
			case "oembedOnly1":
				http.Error(w, "blocked", http.StatusTooManyRequests)
			default:
				http.NotFound(w, r)
			}
		case "/oembed":
			if r.URL.Query().Get("url") == "https://www.youtube.com/watch?v=oembedOnly1" {
				_, _ = w.Write([]byte(`{"title":"Fallback OEmbed Track","author_name":"Fallback Artist","thumbnail_url":"https://img/fb.jpg"}`))
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	yr := NewYouTubeResolver()
	yr.HTTPClient = srv.Client()
	yr.BaseURL = srv.URL
	ctx := context.Background()

	// 1. Full album with chapters + deduplication + CD track number reset.
	tracks, multi, err := yr.ResolveVideoTracks(ctx, "https://www.youtube.com/watch?v=OB6X1AZgyWo", 50)
	if err != nil {
		t.Fatalf("ResolveVideoTracks(OB6X1AZgyWo) error: %v", err)
	}
	if !multi || len(tracks) != 4 {
		t.Fatalf("expected 4 deduplicated multi tracks, got multi=%v len=%d (%+v)", multi, len(tracks), tracks)
	}
	if tracks[0].Title != "Albibeno" || tracks[0].Artist != "Infected Mushroom" || tracks[0].DurationMs != 421000 {
		t.Fatalf("unexpected track 0: %+v", tracks[0])
	}
	if tracks[2].Title != "Converting Vegetarians" || tracks[2].Artist != "Infected Mushroom" {
		t.Fatalf("unexpected track 2: %+v", tracks[2])
	}
	if tracks[3].Title != "Elevation" || tracks[3].DurationMs != (9194*1000-8877000) {
		t.Fatalf("unexpected track 3: %+v", tracks[3])
	}

	// 2. Song-only chapters inherit artist from video title instead of uploader channel.
	tracks, multi, err = yr.ResolveVideoTracks(ctx, "https://www.youtube.com/watch?v=albumNoArt1", 50)
	if err != nil || !multi || len(tracks) != 3 {
		t.Fatalf("ResolveVideoTracks(albumNoArt1) = (%d, %v, %v)", len(tracks), multi, err)
	}
	if tracks[2].Title != "Time" || tracks[2].Artist != "Pink Floyd" {
		t.Fatalf("expected artist Pink Floyd for chapter 'Time', got %+v", tracks[2])
	}

	// 3. Description tracklist fallback when chapterRenderer is absent.
	tracks, multi, err = yr.ResolveVideoTracks(ctx, "https://www.youtube.com/watch?v=descOnly123", 50)
	if err != nil || !multi || len(tracks) != 3 {
		t.Fatalf("ResolveVideoTracks(descOnly123) = (%d, %v, %v)", len(tracks), multi, err)
	}
	if tracks[0].Artist != "Kavinsky" || tracks[0].Title != "Nightcall" || tracks[0].DurationMs != 255000 {
		t.Fatalf("unexpected desc track 0: %+v", tracks[0])
	}
	if tracks[1].Artist != "Timecop1983" || tracks[1].Title != "On the Run" || tracks[1].DurationMs != 255000 {
		t.Fatalf("unexpected desc track 1: %+v", tracks[1])
	}
	if tracks[2].Artist != "The Midnight" || tracks[2].Title != "Sunset" || tracks[2].DurationMs != 390000 {
		t.Fatalf("unexpected desc track 2: %+v", tracks[2])
	}

	// 4. Single song with Intro/Verse/Chorus/Outro chapters stays 1 track.
	tracks, multi, err = yr.ResolveVideoTracks(ctx, "https://www.youtube.com/watch?v=singleSong1", 50)
	if err != nil || multi || len(tracks) != 1 {
		t.Fatalf("expected single track for song-structure chapters, got multi=%v len=%d err=%v", multi, len(tracks), err)
	}

	// 5. Watch failure falls back cleanly to oEmbed single track.
	tracks, multi, err = yr.ResolveVideoTracks(ctx, "https://www.youtube.com/watch?v=oembedOnly1", 50)
	if err != nil || multi || len(tracks) != 1 || tracks[0].Title != "Fallback OEmbed Track" {
		t.Fatalf("expected oEmbed fallback single track, got multi=%v len=%d (%+v) err=%v", multi, len(tracks), tracks, err)
	}

	// 6. Track number stripping preserves band name "311 - Amber" when not repeated dash-number pattern.
	if got := stripChapterTrackNumber("311 - Amber", false); got != "311 - Amber" {
		t.Fatalf("stripChapterTrackNumber(\"311 - Amber\", false) = %q, want \"311 - Amber\"", got)
	}
	if got := stripChapterTrackNumber("01 - First Track", false); got != "First Track" {
		t.Fatalf("stripChapterTrackNumber(\"01 - First Track\", false) = %q, want \"First Track\"", got)
	}
}
