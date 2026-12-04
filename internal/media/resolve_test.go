package media

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClassifyInput(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantSource Source
		wantQuery  string
		wantSearch bool
		wantErr    bool
	}{
		{
			name:       "spotify URL",
			raw:        "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT?si=123",
			wantSource: SourceSpotify,
			wantQuery:  "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT?si=123",
		},
		{
			name:       "spotify URI",
			raw:        "spotify:track:4cOdK2wGLETKBW3PvgPWqT",
			wantSource: SourceSpotify,
			wantQuery:  "spotify:track:4cOdK2wGLETKBW3PvgPWqT",
		},
		{
			name:       "spotify short link with angle brackets",
			raw:        "<https://spotify.link/abc123>",
			wantSource: SourceSpotify,
			wantQuery:  "https://spotify.link/abc123",
		},
		{
			name:       "youtube watch URL",
			raw:        "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			wantSource: SourceYouTube,
			wantQuery:  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		},
		{
			name:       "youtube short URL",
			raw:        "https://youtu.be/dQw4w9WgXcQ",
			wantSource: SourceYouTube,
			wantQuery:  "https://youtu.be/dQw4w9WgXcQ",
		},
		{
			name:       "youtube music URL",
			raw:        "https://music.youtube.com/watch?v=dQw4w9WgXcQ",
			wantSource: SourceYouTube,
			wantQuery:  "https://music.youtube.com/watch?v=dQw4w9WgXcQ",
		},
		{
			name:       "soundcloud track URL",
			raw:        "https://soundcloud.com/artist/track-name",
			wantSource: SourceSoundCloud,
			wantQuery:  "https://soundcloud.com/artist/track-name",
		},
		{
			name:       "soundcloud short URL",
			raw:        "https://on.soundcloud.com/xyz999",
			wantSource: SourceSoundCloud,
			wantQuery:  "https://on.soundcloud.com/xyz999",
		},
		{
			name:       "plain text search classifies as SourceSearch without ytsearch1 prefix",
			raw:        "daft punk around the world",
			wantSource: SourceSearch,
			wantQuery:  "daft punk around the world",
			wantSearch: true,
		},
		{
			name:    "unsupported URL host",
			raw:     "https://example.com/song.mp3",
			wantErr: true,
		},
		{
			name:    "empty input",
			raw:     "   ",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, query, isSearch, err := ClassifyInput(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got src=%q query=%q", tc.raw, src, query)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if src != tc.wantSource || query != tc.wantQuery || isSearch != tc.wantSearch {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)", src, query, isSearch, tc.wantSource, tc.wantQuery, tc.wantSearch)
			}
		})
	}

	if SourceSearch.Label() != "Search" {
		t.Fatalf("SourceSearch.Label() = %q, want Search", SourceSearch.Label())
	}
}

func TestIsPlaylistURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "youtube playlist URL",
			raw:  "https://www.youtube.com/playlist?list=PL1234567890",
			want: true,
		},
		{
			name: "youtube music playlist URL",
			raw:  "https://music.youtube.com/playlist?list=OLAK5uy_abc123",
			want: true,
		},
		{
			name: "youtube mobile playlist URL with angle brackets",
			raw:  "<https://m.youtube.com/playlist?list=PL1234567890>",
			want: true,
		},
		{
			name: "youtube watch URL with list only and no v param",
			raw:  "https://www.youtube.com/watch?list=PL1234567890",
			want: true,
		},
		{
			name: "youtube single watch URL with list param stays single track",
			raw:  "https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=RDdQw4w9WgXcQ",
			want: false,
		},
		{
			name: "youtu.be single video with list param stays single track",
			raw:  "https://youtu.be/dQw4w9WgXcQ?list=PL1234567890",
			want: false,
		},
		{
			name: "youtube playlist path without list param",
			raw:  "https://www.youtube.com/playlist",
			want: false,
		},
		{
			name: "soundcloud set URL",
			raw:  "https://soundcloud.com/djtest/sets/late-night-mix",
			want: true,
		},
		{
			name: "soundcloud mobile set URL",
			raw:  "https://m.soundcloud.com/djtest/sets/late-night-mix/",
			want: true,
		},
		{
			name: "soundcloud secret set URL",
			raw:  "https://soundcloud.com/djtest/sets/late-night-mix/s-secretToken",
			want: true,
		},
		{
			name: "soundcloud sets index page without slug",
			raw:  "https://soundcloud.com/djtest/sets/",
			want: false,
		},
		{
			name: "soundcloud single track URL",
			raw:  "https://soundcloud.com/djtest/midnight-vibes",
			want: false,
		},
		{
			name: "soundcloud single track played in set",
			raw:  "https://soundcloud.com/djtest/midnight-vibes?in=djtest/sets/late-night-mix",
			want: false,
		},
		{
			name: "spotify playlist URL is not yt-dlp playlist",
			raw:  "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M",
			want: false,
		},
		{
			name: "plain text query",
			raw:  "lofi beats playlist",
			want: false,
		},
		{
			name: "empty input",
			raw:  "   ",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPlaylistURL(tc.raw); got != tc.want {
				t.Fatalf("IsPlaylistURL(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseYtDlpMetadata(t *testing.T) {
	t.Run("soundcloud track without stream URL", func(t *testing.T) {
		raw := []byte(`{
			"title": "Midnight Vibes",
			"uploader": "DJ Test",
			"duration": 185.2,
			"webpage_url": "https://soundcloud.com/djtest/midnight-vibes",
			"thumbnail": "https://i1.sndcdn.com/artworks-test-t500x500.jpg",
			"extractor_key": "Soundcloud"
		}`)
		got, err := parseYtDlpMetadata(raw, SourceSoundCloud)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata error: %v", err)
		}
		if got.Source != SourceSoundCloud || got.Title != "Midnight Vibes" ||
			got.Artist != "DJ Test" || got.DurationMs != 185200 ||
			got.URL != "https://soundcloud.com/djtest/midnight-vibes" {
			t.Fatalf("unexpected track: %+v", got)
		}
		if got.StreamURL != "" || len(got.HTTPHeaders) != 0 || !got.ResolvedAt.IsZero() {
			t.Fatalf("expected empty stream cache fields, got stream=%q headers=%v resolvedAt=%v", got.StreamURL, got.HTTPHeaders, got.ResolvedAt)
		}
	})

	t.Run("direct soundcloud audio stream URL and HTTP headers", func(t *testing.T) {
		before := time.Now()
		raw := []byte(`{
			"title": "Midnight Vibes",
			"uploader": "DJ Test",
			"duration": 185.2,
			"webpage_url": "https://soundcloud.com/djtest/midnight-vibes",
			"url": "https://cf-media.sndcdn.com/track-128.mp3",
			"protocol": "https",
			"ext": "mp3",
			"acodec": "mp3",
			"vcodec": "none",
			"http_headers": {
				"User-Agent": "Mozilla/5.0",
				"Accept": "*/*"
			},
			"extractor_key": "Soundcloud"
		}`)
		got, err := parseYtDlpMetadata(raw, SourceSoundCloud)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata error: %v", err)
		}
		if got.StreamURL != "https://cf-media.sndcdn.com/track-128.mp3" {
			t.Fatalf("StreamURL = %q", got.StreamURL)
		}
		if got.HTTPHeaders["User-Agent"] != "Mozilla/5.0" || got.HTTPHeaders["Accept"] != "*/*" {
			t.Fatalf("HTTPHeaders = %v", got.HTTPHeaders)
		}
		if got.ResolvedAt.Before(before) || got.ResolvedAt.IsZero() {
			t.Fatalf("ResolvedAt = %v, expected >= %v", got.ResolvedAt, before)
		}
	})

	t.Run("skips m3u8/dash/video-only and picks highest ABR direct audio from formats", func(t *testing.T) {
		raw := []byte(`{
			"title": "Midnight Vibes",
			"uploader": "DJ Test",
			"duration": 185.2,
			"webpage_url": "https://soundcloud.com/djtest/midnight-vibes",
			"url": "https://cf-hls-media.sndcdn.com/playlist.m3u8",
			"protocol": "m3u8_native",
			"extractor_key": "Soundcloud",
			"formats": [
				{
					"format_id": "hls_opus",
					"url": "https://cf-hls-media.sndcdn.com/playlist.m3u8",
					"protocol": "m3u8_native",
					"acodec": "opus",
					"vcodec": "none",
					"abr": 160
				},
				{
					"format_id": "dash_audio",
					"url": "https://cf-dash.sndcdn.com/manifest.mpd",
					"protocol": "http_dash_segments",
					"acodec": "aac",
					"vcodec": "none",
					"abr": 256
				},
				{
					"format_id": "http_mp3_low",
					"url": "https://cf-media.sndcdn.com/track-64.mp3",
					"protocol": "http",
					"acodec": "mp3",
					"vcodec": "none",
					"abr": 64
				},
				{
					"format_id": "http_mp3_128",
					"url": "https://cf-media.sndcdn.com/track-128.mp3",
					"protocol": "https",
					"acodec": "mp3",
					"vcodec": "none",
					"abr": 128,
					"http_headers": {
						"Referer": "https://soundcloud.com/"
					}
				}
			]
		}`)
		got, err := parseYtDlpMetadata(raw, SourceSoundCloud)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata error: %v", err)
		}
		if got.StreamURL != "https://cf-media.sndcdn.com/track-128.mp3" {
			t.Fatalf("StreamURL = %q, want track-128.mp3", got.StreamURL)
		}
		if got.HTTPHeaders["Referer"] != "https://soundcloud.com/" {
			t.Fatalf("HTTPHeaders = %v", got.HTTPHeaders)
		}
	})

	t.Run("scsearch1 entries wrapper with leading null entry", func(t *testing.T) {
		raw := []byte(`{
			"extractor_key": "SoundcloudSearch",
			"entries": [
				null,
				{
					"title": "Around the World",
					"artist": "Daft Punk",
					"duration": 429,
					"webpage_url": "https://soundcloud.com/daft-punk/around-the-world",
					"url": "https://cf-media.sndcdn.com/around-the-world.mp3",
					"protocol": "https",
					"thumbnails": [
						{"url": "https://i1.sndcdn.com/small.jpg", "width": 120, "height": 90},
						{"url": "https://i1.sndcdn.com/large.jpg", "width": 500, "height": 500}
					],
					"extractor_key": "Soundcloud"
				}
			]
		}`)
		got, err := parseYtDlpMetadata(raw, SourceSoundCloud)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata search error: %v", err)
		}
		if got.Source != SourceSoundCloud || got.Title != "Around the World" || got.Artist != "Daft Punk" || got.DurationMs != 429000 {
			t.Fatalf("unexpected search track: %+v", got)
		}
		if got.StreamURL != "https://cf-media.sndcdn.com/around-the-world.mp3" {
			t.Fatalf("StreamURL = %q", got.StreamURL)
		}
		if got.ThumbnailURL != "https://i1.sndcdn.com/large.jpg" {
			t.Fatalf("ThumbnailURL = %q", got.ThumbnailURL)
		}
	})

	t.Run("empty playlist or zero-result search returns error", func(t *testing.T) {
		emptyPlaylist := []byte(`{
			"_type": "playlist",
			"title": "Empty Set",
			"webpage_url": "https://soundcloud.com/djtest/sets/empty",
			"extractor_key": "SoundcloudSet",
			"entries": []
		}`)
		if got, err := parseYtDlpMetadata(emptyPlaylist, SourceSoundCloud); err == nil {
			t.Fatalf("expected error for empty playlist metadata, got %+v", got)
		}

		emptySearch := []byte(`{
			"_type": "playlist",
			"webpage_url": "scsearch1:nonexistent query",
			"extractor_key": "SoundcloudSearch",
			"entries": []
		}`)
		if got, err := parseYtDlpMetadata(emptySearch, SourceSoundCloud); err == nil {
			t.Fatalf("expected error for zero-result search metadata, got %+v", got)
		}
	})
}

func TestParseYtDlpPlaylist(t *testing.T) {
	t.Run("soundcloud sets playlist parsing", func(t *testing.T) {
		raw := []byte(`{
			"_type": "playlist",
			"extractor_key": "SoundcloudSet",
			"entries": [
				{
					"ie_key": "Soundcloud",
					"url": "https://soundcloud.com/artist/track-one",
					"title": "Track One",
					"uploader": "Artist A",
					"duration": 180.5
				},
				null,
				{
					"ie_key": "Soundcloud",
					"webpage_url": "https://soundcloud.com/artist/track-two",
					"title": "Track Two",
					"uploader": "Artist B",
					"duration": 200
				}
			]
		}`)

		tracks, err := parseYtDlpPlaylist(raw, SourceSoundCloud, 50)
		if err != nil {
			t.Fatalf("parseYtDlpPlaylist soundcloud error: %v", err)
		}
		if len(tracks) != 2 {
			t.Fatalf("len(tracks) = %d, want 2", len(tracks))
		}
		if tracks[0].Source != SourceSoundCloud || tracks[0].URL != "https://soundcloud.com/artist/track-one" || tracks[0].DurationMs != 180500 {
			t.Fatalf("tracks[0] = %+v", tracks[0])
		}
		if tracks[1].Source != SourceSoundCloud || tracks[1].URL != "https://soundcloud.com/artist/track-two" || tracks[1].Artist != "Artist B" {
			t.Fatalf("tracks[1] = %+v", tracks[1])
		}
		if tracks[0].StreamURL != "" || tracks[1].StreamURL != "" {
			t.Fatalf("flat playlist entries should not populate StreamURL")
		}
	})

	t.Run("enforces 50-track default cap and custom maxPlaylist", func(t *testing.T) {
		entries := make([]*ytDlpInfo, 0, 75)
		for i := 1; i <= 75; i++ {
			entries = append(entries, &ytDlpInfo{
				IEKey:    "Soundcloud",
				ID:       fmt.Sprintf("sc%08d", i),
				URL:      fmt.Sprintf("https://soundcloud.com/artist/track-%d", i),
				Title:    fmt.Sprintf("Track %d", i),
				Uploader: "Artist",
				Duration: 120,
			})
		}
		payload, err := json.Marshal(ytDlpInfo{
			ExtractorKey: "SoundcloudSet",
			Entries:      entries,
		})
		if err != nil {
			t.Fatalf("marshal playlist: %v", err)
		}

		gotDefault, err := parseYtDlpPlaylist(payload, SourceSoundCloud, 0)
		if err != nil {
			t.Fatalf("parseYtDlpPlaylist default cap error: %v", err)
		}
		if len(gotDefault) != DefaultMaxPlaylistTracks {
			t.Fatalf("len(gotDefault) = %d, want %d", len(gotDefault), DefaultMaxPlaylistTracks)
		}
		if gotDefault[0].Title != "Track 1" || gotDefault[49].Title != "Track 50" {
			t.Fatalf("unexpected boundary tracks: first=%q last=%q", gotDefault[0].Title, gotDefault[49].Title)
		}

		gotCustom, err := parseYtDlpPlaylist(payload, SourceSoundCloud, 5)
		if err != nil {
			t.Fatalf("parseYtDlpPlaylist custom cap error: %v", err)
		}
		if len(gotCustom) != 5 {
			t.Fatalf("len(gotCustom) = %d, want 5", len(gotCustom))
		}
	})

	t.Run("empty playlist with entries [] returns error", func(t *testing.T) {
		raw := []byte(`{
			"_type": "playlist",
			"title": "Empty Playlist",
			"webpage_url": "https://soundcloud.com/artist/sets/empty",
			"extractor_key": "SoundcloudSet",
			"entries": []
		}`)
		if got, err := parseYtDlpPlaylist(raw, SourceSoundCloud, 50); err == nil {
			t.Fatalf("expected error for empty playlist, got %+v", got)
		}
	})
}

func writeFakeYtDlpScript(t *testing.T, argsDumpPath, jsonResponse string) string {
	t.Helper()
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "response.json")
	if err := os.WriteFile(jsonPath, []byte(jsonResponse), 0o600); err != nil {
		t.Fatalf("write json fixture: %v", err)
	}

	if runtime.GOOS == "windows" {
		scriptPath := filepath.Join(dir, "fake-yt-dlp.cmd")
		script := fmt.Sprintf("@echo off\r\necho %%* > \"%s\"\r\ntype \"%s\"\r\n", argsDumpPath, jsonPath)
		if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
			t.Fatalf("write cmd script: %v", err)
		}
		return scriptPath
	}

	scriptPath := filepath.Join(dir, "fake-yt-dlp.sh")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" > %q\ncat %q\n", argsDumpPath, jsonPath)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write sh script: %v", err)
	}
	return scriptPath
}

func TestResolverResolveInputSearchAndStream(t *testing.T) {
	ctx := context.Background()

	t.Run("ResolveInput rejects spotify URL, youtube URL, and empty input", func(t *testing.T) {
		r := NewResolver("")
		if _, _, err := r.ResolveInput(ctx, "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT", 50); err == nil {
			t.Fatalf("expected error for Spotify URL")
		}
		if _, _, err := r.ResolveInput(ctx, "https://www.youtube.com/watch?v=dQw4w9WgXcQ", 50); err == nil || !strings.Contains(err.Error(), "metadata matching") {
			t.Fatalf("expected metadata matching error for YouTube URL, got: %v", err)
		}
		if _, _, err := r.ResolveInput(ctx, "   ", 50); err == nil {
			t.Fatalf("expected error for empty input")
		}
	})

	t.Run("Resolve rejects YouTube URLs, ytsearch targets, and YouTube output", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		ytOutBin := writeFakeYtDlpScript(t, argsDump, `{
			"title": "Sneaky YT",
			"webpage_url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			"extractor_key": "Youtube"
		}`)
		r := &Resolver{YtDlpBin: ytOutBin}

		for _, target := range []string{
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			"https://youtu.be/dQw4w9WgXcQ",
			"ytsearch1:daft punk",
			"ytsearch:daft punk",
		} {
			if _, err := r.Resolve(ctx, target, ""); err == nil || !strings.Contains(err.Error(), "YouTube audio streaming is disabled") {
				t.Fatalf("Resolve(%q) = %v, want YouTube audio streaming disabled error", target, err)
			}
		}
		if _, err := r.Resolve(ctx, "https://soundcloud.com/a/b", SourceYouTube); err == nil {
			t.Fatalf("expected Resolve with SourceYouTube hint to fail")
		}
		if _, err := r.Resolve(ctx, "https://soundcloud.com/a/b", SourceSoundCloud); err == nil || !strings.Contains(err.Error(), "YouTube audio streaming is disabled") {
			t.Fatalf("expected Resolve to reject YouTube metadata returned by yt-dlp, got: %v", err)
		}
	})

	t.Run("ResolveInput plain text and scsearch prefix search SoundCloud via scsearch1:", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"extractor_key": "SoundcloudSearch",
			"entries": [{
				"title": "Around the World",
				"uploader": "Daft Punk",
				"duration": 429,
				"webpage_url": "https://soundcloud.com/daft-punk/around-the-world",
				"url": "https://cf-media.sndcdn.com/around-the-world.mp3",
				"protocol": "https",
				"extractor_key": "Soundcloud"
			}]
		}`)

		r := &Resolver{YtDlpBin: bin}
		tracks, isPlaylist, err := r.ResolveInput(ctx, "daft punk around the world", 0)
		if err != nil {
			t.Fatalf("ResolveInput plain text error: %v", err)
		}
		if isPlaylist || len(tracks) != 1 || tracks[0].Source != SourceSoundCloud {
			t.Fatalf("got isPlaylist=%v tracks=%+v", isPlaylist, tracks)
		}
		argBytes, err := os.ReadFile(argsDump)
		if err != nil {
			t.Fatalf("read args dump: %v", err)
		}
		argsStr := string(argBytes)
		for _, want := range []string{"--default-search", "scsearch", "scsearch1:daft punk around the world"} {
			if !strings.Contains(argsStr, want) {
				t.Fatalf("yt-dlp args %q missing %q", argsStr, want)
			}
		}

		// Explicit scsearch1: prefix strips duplicate prefix before calling Resolve.
		if _, _, err := r.ResolveInput(ctx, "scsearch1:daft punk", 0); err != nil {
			t.Fatalf("ResolveInput scsearch1 error: %v", err)
		}
		argBytes2, err := os.ReadFile(argsDump)
		if err != nil {
			t.Fatalf("read args dump 2: %v", err)
		}
		if !strings.Contains(string(argBytes2), "scsearch1:daft punk") || strings.Contains(string(argBytes2), "scsearch1:scsearch1:") {
			t.Fatalf("unexpected args for scsearch1 input: %q", string(argBytes2))
		}

		if _, err := r.ResolveSoundCloudSearch(ctx, "scsearch1:   "); err == nil {
			t.Fatalf("expected empty SoundCloud search query to fail")
		}
	})

	t.Run("ResolveInput SoundCloud single track populates StreamURL and HTTPHeaders", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"title": "Test Song",
			"uploader": "Test Artist",
			"duration": 200,
			"webpage_url": "https://soundcloud.com/testartist/test-song",
			"url": "https://cf-media.sndcdn.com/test-song.mp3",
			"protocol": "https",
			"acodec": "mp3",
			"vcodec": "none",
			"http_headers": {"User-Agent": "TestUA"},
			"extractor_key": "Soundcloud"
		}`)

		r := &Resolver{YtDlpBin: bin}
		tracks, isPlaylist, err := r.ResolveInput(ctx, "https://soundcloud.com/testartist/test-song", 0)
		if err != nil {
			t.Fatalf("ResolveInput single error: %v", err)
		}
		if isPlaylist || len(tracks) != 1 {
			t.Fatalf("got isPlaylist=%v len=%d, want false, 1", isPlaylist, len(tracks))
		}
		if tracks[0].StreamURL != "https://cf-media.sndcdn.com/test-song.mp3" || tracks[0].HTTPHeaders["User-Agent"] != "TestUA" {
			t.Fatalf("unexpected stream fields: %+v", tracks[0])
		}
		argBytes, err := os.ReadFile(argsDump)
		if err != nil {
			t.Fatalf("read args dump: %v", err)
		}
		argsStr := string(argBytes)
		for _, want := range []string{"--dump-single-json", "--no-playlist", "-f", "bestaudio/best", "--default-search", "scsearch"} {
			if !strings.Contains(argsStr, want) {
				t.Fatalf("yt-dlp args %q missing %q", argsStr, want)
			}
		}
	})

	t.Run("ResolveInput SoundCloud set playlist uses --flat-playlist and default --playlist-end 50", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"_type": "playlist",
			"extractor_key": "SoundcloudSet",
			"entries": [
				{"ie_key": "Soundcloud", "url": "https://soundcloud.com/dj/one", "title": "One", "uploader": "DJ", "duration": 60},
				{"ie_key": "Soundcloud", "url": "https://soundcloud.com/dj/two", "title": "Two", "uploader": "DJ", "duration": 90}
			]
		}`)

		r := &Resolver{YtDlpBin: bin}
		tracks, isPlaylist, err := r.ResolveInput(ctx, "https://soundcloud.com/dj/sets/late-night", 0)
		if err != nil {
			t.Fatalf("ResolveInput playlist error: %v", err)
		}
		if !isPlaylist || len(tracks) != 2 {
			t.Fatalf("got isPlaylist=%v len=%d, want true, 2", isPlaylist, len(tracks))
		}
		argBytes, err := os.ReadFile(argsDump)
		if err != nil {
			t.Fatalf("read args dump: %v", err)
		}
		argsStr := string(argBytes)
		for _, want := range []string{"--flat-playlist", "--playlist-end", "50", "--dump-single-json"} {
			if !strings.Contains(argsStr, want) {
				t.Fatalf("yt-dlp args %q missing %q", argsStr, want)
			}
		}
	})

	t.Run("ResolveStream rejects YouTube URLs and resolves SoundCloud direct StreamURL", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"title": "Next Track",
			"webpage_url": "https://soundcloud.com/artist/next-track",
			"url": "https://cf-media.sndcdn.com/next-track.mp3",
			"protocol": "https",
			"http_headers": {"User-Agent": "WarmUA", "Accept-Language": "en-US"},
			"extractor_key": "Soundcloud"
		}`)

		r := &Resolver{YtDlpBin: bin}
		if _, _, err := r.ResolveStream(ctx, "https://www.youtube.com/watch?v=next1234567"); err == nil || !strings.Contains(err.Error(), "YouTube audio streaming is disabled") {
			t.Fatalf("expected ResolveStream to reject YouTube URL, got: %v", err)
		}

		streamURL, headers, err := r.ResolveStream(ctx, "https://soundcloud.com/artist/next-track")
		if err != nil {
			t.Fatalf("ResolveStream error: %v", err)
		}
		if streamURL != "https://cf-media.sndcdn.com/next-track.mp3" {
			t.Fatalf("streamURL = %q", streamURL)
		}
		if headers["User-Agent"] != "WarmUA" || headers["Accept-Language"] != "en-US" {
			t.Fatalf("headers = %v", headers)
		}
	})

	t.Run("ResolveStream errors when no direct stream URL available", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"title": "HLS Only",
			"webpage_url": "https://soundcloud.com/artist/hls-only",
			"url": "https://cf-hls-media.sndcdn.com/playlist.m3u8",
			"protocol": "m3u8_native",
			"extractor_key": "Soundcloud"
		}`)

		r := &Resolver{YtDlpBin: bin}
		if _, _, err := r.ResolveStream(ctx, "https://soundcloud.com/artist/hls-only"); err == nil {
			t.Fatalf("expected error when no direct HTTP stream URL exists")
		}
	})

	t.Run("ResolveYouTubeMetadata uses HTTP resolver only and never invokes yt-dlp", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/oembed":
				_, _ = w.Write([]byte(`{"title":"Daft Punk - One More Time (Official Video)","author_name":"Daft Punk"}`))
			case "/playlist":
				_, _ = w.Write([]byte(`<html><script>var ytInitialData = {"contents":{"items":[{"playlistVideoRenderer":{"videoId":"vid00000001","title":{"runs":[{"text":"Track 1"}]},"shortBylineText":{"runs":[{"text":"Artist 1"}]},"lengthSeconds":"90","isPlayable":true}}]}};</script></html>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		r := &Resolver{
			YtDlpBin: filepath.Join(t.TempDir(), "nonexistent-yt-dlp"),
			YouTube: &YouTubeResolver{
				HTTPClient: srv.Client(),
				BaseURL:    srv.URL,
			},
		}

		tracks, isPL, err := r.ResolveYouTubeMetadata(ctx, "https://www.youtube.com/watch?v=FGBhQbmPwH8", 50)
		if err != nil {
			t.Fatalf("ResolveYouTubeMetadata(track) error: %v", err)
		}
		if isPL || len(tracks) != 1 || tracks[0].Source != SourceYouTube || tracks[0].Title != "Daft Punk - One More Time (Official Video)" {
			t.Fatalf("unexpected single metadata result: isPL=%v tracks=%+v", isPL, tracks)
		}

		plTracks, isPL, err := r.ResolveYouTubeMetadata(ctx, "https://www.youtube.com/playlist?list=PL1234", 50)
		if err != nil {
			t.Fatalf("ResolveYouTubeMetadata(playlist) error: %v", err)
		}
		if !isPL || len(plTracks) != 1 || plTracks[0].Title != "Track 1" {
			t.Fatalf("unexpected playlist metadata result: isPL=%v tracks=%+v", isPL, plTracks)
		}
	})
}

func TestDedupeNonEmptyStrings(t *testing.T) {
	got := DedupeNonEmptyStrings(" ", "u1", " u2 ", "u1", "", "u3", "u2")
	want := []string{"u1", "u2", "u3"}
	if !slices.Equal(got, want) {
		t.Fatalf("DedupeNonEmptyStrings = %v, want %v", got, want)
	}
	if got := DedupeNonEmptyStrings("  ", ""); got != nil {
		t.Fatalf("DedupeNonEmptyStrings(blank) = %v, want nil", got)
	}
}

func TestScaleFloat32PCMInPlace(t *testing.T) {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint32(buf[0:4], math.Float32bits(0.8))
	binary.LittleEndian.PutUint32(buf[4:8], math.Float32bits(-0.4))

	scaleFloat32PCMInPlace(buf, 0.5)

	s0 := math.Float32frombits(binary.LittleEndian.Uint32(buf[0:4]))
	s1 := math.Float32frombits(binary.LittleEndian.Uint32(buf[4:8]))
	if math.Abs(float64(s0-0.4)) > 1e-6 || math.Abs(float64(s1-(-0.2))) > 1e-6 {
		t.Fatalf("scaled samples = (%v, %v), want (0.4, -0.2)", s0, s1)
	}

	scaleFloat32PCMInPlace(buf, 0)
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("byte %d = %d, want 0 after zero gain", i, b)
		}
	}
}
