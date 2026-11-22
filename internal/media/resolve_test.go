package media

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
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
			name:       "plain text search defaults to youtube",
			raw:        "daft punk around the world",
			wantSource: SourceYouTube,
			wantQuery:  "ytsearch1:daft punk around the world",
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
	t.Run("direct youtube video without stream URL", func(t *testing.T) {
		raw := []byte(`{
			"title": "Never Gonna Give You Up",
			"uploader": "Rick Astley",
			"duration": 213.5,
			"webpage_url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			"thumbnail": "https://i.ytimg.com/vi/dQw4w9WgXcQ/hqdefault.jpg",
			"extractor_key": "Youtube"
		}`)
		got, err := parseYtDlpMetadata(raw, SourceYouTube)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata error: %v", err)
		}
		if got.Source != SourceYouTube || got.Title != "Never Gonna Give You Up" ||
			got.Artist != "Rick Astley" || got.DurationMs != 213500 ||
			got.URL != "https://www.youtube.com/watch?v=dQw4w9WgXcQ" {
			t.Fatalf("unexpected track: %+v", got)
		}
		if got.StreamURL != "" || len(got.HTTPHeaders) != 0 || !got.ResolvedAt.IsZero() {
			t.Fatalf("expected empty stream cache fields, got stream=%q headers=%v resolvedAt=%v", got.StreamURL, got.HTTPHeaders, got.ResolvedAt)
		}
	})

	t.Run("direct youtube audio stream URL and HTTP headers", func(t *testing.T) {
		before := time.Now()
		raw := []byte(`{
			"title": "Never Gonna Give You Up",
			"uploader": "Rick Astley",
			"duration": 213.5,
			"webpage_url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			"url": "https://rr3---sn-test.googlevideo.com/videoplayback?itag=251&mime=audio%2Fwebm",
			"protocol": "https",
			"ext": "webm",
			"acodec": "opus",
			"vcodec": "none",
			"http_headers": {
				"User-Agent": "Mozilla/5.0",
				"Accept": "*/*"
			},
			"extractor_key": "Youtube"
		}`)
		got, err := parseYtDlpMetadata(raw, SourceYouTube)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata error: %v", err)
		}
		if got.StreamURL != "https://rr3---sn-test.googlevideo.com/videoplayback?itag=251&mime=audio%2Fwebm" {
			t.Fatalf("StreamURL = %q", got.StreamURL)
		}
		if got.HTTPHeaders["User-Agent"] != "Mozilla/5.0" || got.HTTPHeaders["Accept"] != "*/*" {
			t.Fatalf("HTTPHeaders = %v", got.HTTPHeaders)
		}
		if got.ResolvedAt.Before(before) || got.ResolvedAt.IsZero() {
			t.Fatalf("ResolvedAt = %v, expected >= %v", got.ResolvedAt, before)
		}
	})

	t.Run("extracts audio format from requested_formats with fallback headers", func(t *testing.T) {
		raw := []byte(`{
			"title": "Merged Track",
			"uploader": "Artist",
			"duration": 180,
			"webpage_url": "https://www.youtube.com/watch?v=abc12345678",
			"http_headers": {
				"User-Agent": "TopLevelUA"
			},
			"requested_formats": [
				{
					"format_id": "137",
					"url": "https://rr1.googlevideo.com/video-only",
					"protocol": "https",
					"acodec": "none",
					"vcodec": "avc1",
					"tbr": 3500
				},
				{
					"format_id": "251",
					"url": "https://rr1.googlevideo.com/audio-opus",
					"protocol": "https",
					"acodec": "opus",
					"vcodec": "none",
					"abr": 160
				}
			],
			"extractor_key": "Youtube"
		}`)
		got, err := parseYtDlpMetadata(raw, SourceYouTube)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata error: %v", err)
		}
		if got.StreamURL != "https://rr1.googlevideo.com/audio-opus" {
			t.Fatalf("StreamURL = %q, want audio-opus", got.StreamURL)
		}
		if got.HTTPHeaders["User-Agent"] != "TopLevelUA" {
			t.Fatalf("HTTPHeaders = %v, want fallback TopLevelUA", got.HTTPHeaders)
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
				},
				{
					"format_id": "rtmp_bad",
					"url": "rtmp://media.example.com/live",
					"protocol": "rtmp",
					"acodec": "aac",
					"vcodec": "none",
					"abr": 320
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

	t.Run("does not treat webpage URL or m3u8-only as direct StreamURL", func(t *testing.T) {
		raw := []byte(`{
			"title": "Live Stream",
			"uploader": "Channel",
			"webpage_url": "https://www.youtube.com/watch?v=live1234567",
			"url": "https://manifest.googlevideo.com/api/manifest/hls_playlist/index.m3u8",
			"protocol": "m3u8_native",
			"extractor_key": "Youtube"
		}`)
		got, err := parseYtDlpMetadata(raw, SourceYouTube)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata error: %v", err)
		}
		if got.StreamURL != "" || !got.ResolvedAt.IsZero() {
			t.Fatalf("expected empty StreamURL for m3u8-only track, got %q", got.StreamURL)
		}
	})

	t.Run("ytsearch1 entries wrapper with leading null entry", func(t *testing.T) {
		raw := []byte(`{
			"extractor_key": "YoutubeSearch",
			"entries": [
				null,
				{
					"title": "Around the World",
					"artist": "Daft Punk",
					"duration": 429,
					"webpage_url": "https://www.youtube.com/watch?v=K0HSD_i2DvA",
					"url": "https://rr2.googlevideo.com/videoplayback?itag=251",
					"protocol": "https",
					"thumbnails": [
						{"url": "https://i.ytimg.com/vi/K0HSD_i2DvA/default.jpg", "width": 120, "height": 90},
						{"url": "https://i.ytimg.com/vi/K0HSD_i2DvA/hqdefault.jpg", "width": 480, "height": 360}
					],
					"extractor_key": "Youtube"
				}
			]
		}`)
		got, err := parseYtDlpMetadata(raw, SourceYouTube)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata search error: %v", err)
		}
		if got.Source != SourceYouTube || got.Title != "Around the World" || got.Artist != "Daft Punk" || got.DurationMs != 429000 {
			t.Fatalf("unexpected search track: %+v", got)
		}
		if got.StreamURL != "https://rr2.googlevideo.com/videoplayback?itag=251" {
			t.Fatalf("StreamURL = %q", got.StreamURL)
		}
		if got.ThumbnailURL != "https://i.ytimg.com/vi/K0HSD_i2DvA/hqdefault.jpg" {
			t.Fatalf("ThumbnailURL = %q", got.ThumbnailURL)
		}
	})

	t.Run("soundcloud track", func(t *testing.T) {
		raw := []byte(`{
			"title": "Midnight Vibes",
			"uploader": "DJ Test",
			"duration": 185.2,
			"webpage_url": "https://soundcloud.com/djtest/midnight-vibes",
			"extractor_key": "Soundcloud"
		}`)
		got, err := parseYtDlpMetadata(raw, SourceSoundCloud)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata soundcloud error: %v", err)
		}
		if got.Source != SourceSoundCloud || got.Artist != "DJ Test" || got.DurationMs != 185200 {
			t.Fatalf("unexpected soundcloud track: %+v", got)
		}
	})

	t.Run("empty playlist or zero-result search returns error", func(t *testing.T) {
		emptyPlaylist := []byte(`{
			"_type": "playlist",
			"title": "Empty Playlist",
			"webpage_url": "https://www.youtube.com/playlist?list=PLempty",
			"extractor_key": "YoutubeTab",
			"entries": []
		}`)
		if got, err := parseYtDlpMetadata(emptyPlaylist, SourceYouTube); err == nil {
			t.Fatalf("expected error for empty playlist metadata, got %+v", got)
		}

		emptySearch := []byte(`{
			"_type": "playlist",
			"webpage_url": "ytsearch1:nonexistent query",
			"extractor_key": "YoutubeSearch",
			"entries": []
		}`)
		if got, err := parseYtDlpMetadata(emptySearch, SourceYouTube); err == nil {
			t.Fatalf("expected error for zero-result search metadata, got %+v", got)
		}

		entriesEmptyOnly := []byte(`{
			"webpage_url": "https://www.youtube.com/playlist?list=PLempty2",
			"entries": []
		}`)
		if got, err := parseYtDlpMetadata(entriesEmptyOnly, SourceYouTube); err == nil {
			t.Fatalf("expected error for empty entries slice, got %+v", got)
		}
	})
}

func TestParseYtDlpPlaylist(t *testing.T) {
	t.Run("youtube flat playlist expands IDs and skips deleted entries", func(t *testing.T) {
		raw := []byte(`{
			"_type": "playlist",
			"extractor_key": "YoutubeTab",
			"entries": [
				{
					"ie_key": "Youtube",
					"id": "dQw4w9WgXcQ",
					"url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
					"title": "Never Gonna Give You Up",
					"channel": "Rick Astley",
					"duration": 213,
					"thumbnails": [{"url": "https://i.ytimg.com/vi/dQw4w9WgXcQ/hqdefault.jpg", "width": 480, "height": 360}]
				},
				null,
				{
					"ie_key": "Youtube",
					"id": "deadbeef123",
					"url": "https://www.youtube.com/watch?v=deadbeef123",
					"title": "[Deleted video]"
				},
				{
					"ie_key": "Youtube",
					"id": "priv1234567",
					"url": "https://www.youtube.com/watch?v=priv1234567",
					"title": "[Private video]"
				},
				{
					"ie_key": "Youtube",
					"id": "K0HSD_i2DvA",
					"url": "K0HSD_i2DvA",
					"title": "Around the World",
					"uploader": "Daft Punk",
					"duration": 429.5
				}
			]
		}`)

		tracks, err := parseYtDlpPlaylist(raw, SourceYouTube, 50)
		if err != nil {
			t.Fatalf("parseYtDlpPlaylist error: %v", err)
		}
		if len(tracks) != 2 {
			t.Fatalf("len(tracks) = %d, want 2: %+v", len(tracks), tracks)
		}
		if tracks[0].Source != SourceYouTube || tracks[0].URL != "https://www.youtube.com/watch?v=dQw4w9WgXcQ" ||
			tracks[0].Title != "Never Gonna Give You Up" || tracks[0].Artist != "Rick Astley" ||
			tracks[0].DurationMs != 213000 || tracks[0].ThumbnailURL != "https://i.ytimg.com/vi/dQw4w9WgXcQ/hqdefault.jpg" {
			t.Fatalf("tracks[0] = %+v", tracks[0])
		}
		if tracks[1].URL != "https://www.youtube.com/watch?v=K0HSD_i2DvA" ||
			tracks[1].Title != "Around the World" || tracks[1].Artist != "Daft Punk" ||
			tracks[1].DurationMs != 429500 {
			t.Fatalf("tracks[1] = %+v", tracks[1])
		}
		if tracks[0].StreamURL != "" || tracks[1].StreamURL != "" {
			t.Fatalf("flat playlist entries should not populate StreamURL")
		}
	})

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
	})

	t.Run("enforces 50-track default cap and custom maxPlaylist", func(t *testing.T) {
		entries := make([]*ytDlpInfo, 0, 75)
		for i := 1; i <= 75; i++ {
			id := fmt.Sprintf("vid%08d", i)
			entries = append(entries, &ytDlpInfo{
				IEKey:    "Youtube",
				ID:       id,
				URL:      "https://www.youtube.com/watch?v=" + id,
				Title:    fmt.Sprintf("Track %d", i),
				Uploader: "Channel",
				Duration: 120,
			})
		}
		payload, err := json.Marshal(ytDlpInfo{
			ExtractorKey: "YoutubeTab",
			Entries:      entries,
		})
		if err != nil {
			t.Fatalf("marshal playlist: %v", err)
		}

		gotDefault, err := parseYtDlpPlaylist(payload, SourceYouTube, 0)
		if err != nil {
			t.Fatalf("parseYtDlpPlaylist default cap error: %v", err)
		}
		if len(gotDefault) != DefaultMaxPlaylistTracks {
			t.Fatalf("len(gotDefault) = %d, want %d", len(gotDefault), DefaultMaxPlaylistTracks)
		}
		if gotDefault[0].Title != "Track 1" || gotDefault[49].Title != "Track 50" {
			t.Fatalf("unexpected boundary tracks: first=%q last=%q", gotDefault[0].Title, gotDefault[49].Title)
		}

		gotCustom, err := parseYtDlpPlaylist(payload, SourceYouTube, 5)
		if err != nil {
			t.Fatalf("parseYtDlpPlaylist custom cap error: %v", err)
		}
		if len(gotCustom) != 5 {
			t.Fatalf("len(gotCustom) = %d, want 5", len(gotCustom))
		}
	})

	t.Run("all-deleted playlist returns error", func(t *testing.T) {
		raw := []byte(`{
			"extractor_key": "YoutubeTab",
			"entries": [
				{"id": "x", "url": "https://www.youtube.com/watch?v=x", "title": "[Deleted video]"}
			]
		}`)
		if _, err := parseYtDlpPlaylist(raw, SourceYouTube, 50); err == nil {
			t.Fatalf("expected error for playlist with no playable tracks")
		}
	})

	t.Run("empty playlist with entries [] returns error instead of bogus track", func(t *testing.T) {
		raw := []byte(`{
			"_type": "playlist",
			"title": "Empty Playlist",
			"webpage_url": "https://www.youtube.com/playlist?list=PLempty123",
			"extractor_key": "YoutubeTab",
			"entries": []
		}`)
		if got, err := parseYtDlpPlaylist(raw, SourceYouTube, 50); err == nil {
			t.Fatalf("expected error for empty playlist, got %+v", got)
		}

		typeOnly := []byte(`{
			"_type": "playlist",
			"webpage_url": "https://www.youtube.com/playlist?list=PLempty456",
			"extractor_key": "YoutubeTab"
		}`)
		if got, err := parseYtDlpPlaylist(typeOnly, SourceYouTube, 50); err == nil {
			t.Fatalf("expected error for playlist with omitted entries, got %+v", got)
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

func TestResolverResolveInputAndStream(t *testing.T) {
	ctx := context.Background()

	t.Run("ResolveInput rejects spotify URL and empty input", func(t *testing.T) {
		r := NewResolver("")
		if _, _, err := r.ResolveInput(ctx, "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT", 50); err == nil {
			t.Fatalf("expected error for Spotify URL")
		}
		if _, _, err := r.ResolveInput(ctx, "   ", 50); err == nil {
			t.Fatalf("expected error for empty input")
		}
	})

	t.Run("ResolveInput single track populates StreamURL and HTTPHeaders", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"title": "Test Song",
			"uploader": "Test Artist",
			"duration": 200,
			"webpage_url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			"url": "https://rr1.googlevideo.com/videoplayback?itag=251",
			"protocol": "https",
			"acodec": "opus",
			"vcodec": "none",
			"http_headers": {"User-Agent": "TestUA"},
			"extractor_key": "Youtube"
		}`)

		r := &Resolver{YtDlpBin: bin}
		tracks, isPlaylist, err := r.ResolveInput(ctx, "https://www.youtube.com/watch?v=dQw4w9WgXcQ", 0)
		if err != nil {
			t.Fatalf("ResolveInput single error: %v", err)
		}
		if isPlaylist || len(tracks) != 1 {
			t.Fatalf("got isPlaylist=%v len=%d, want false, 1", isPlaylist, len(tracks))
		}
		if tracks[0].StreamURL != "https://rr1.googlevideo.com/videoplayback?itag=251" || tracks[0].HTTPHeaders["User-Agent"] != "TestUA" {
			t.Fatalf("unexpected stream fields: %+v", tracks[0])
		}
		argBytes, err := os.ReadFile(argsDump)
		if err != nil {
			t.Fatalf("read args dump: %v", err)
		}
		argsStr := string(argBytes)
		for _, want := range []string{"--dump-single-json", "--no-playlist", "-f", "bestaudio/best"} {
			if !strings.Contains(argsStr, want) {
				t.Fatalf("yt-dlp args %q missing %q", argsStr, want)
			}
		}
	})

	t.Run("ResolveInput playlist uses --flat-playlist and default --playlist-end 50", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"_type": "playlist",
			"extractor_key": "YoutubeTab",
			"entries": [
				{"ie_key": "Youtube", "id": "vid1", "url": "https://www.youtube.com/watch?v=vid1", "title": "One", "uploader": "Ch", "duration": 60},
				{"ie_key": "Youtube", "id": "vid2", "url": "https://www.youtube.com/watch?v=vid2", "title": "Two", "uploader": "Ch", "duration": 90}
			]
		}`)

		r := &Resolver{YtDlpBin: bin}
		tracks, isPlaylist, err := r.ResolveInput(ctx, "https://www.youtube.com/playlist?list=PLabc123", 0)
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

	t.Run("ResolveStream returns direct StreamURL and headers", func(t *testing.T) {
		argsDump := filepath.Join(t.TempDir(), "args.txt")
		bin := writeFakeYtDlpScript(t, argsDump, `{
			"title": "Next Track",
			"webpage_url": "https://www.youtube.com/watch?v=next1234567",
			"url": "https://rr5.googlevideo.com/videoplayback?itag=251",
			"protocol": "https",
			"http_headers": {"User-Agent": "WarmUA", "Accept-Language": "en-US"},
			"extractor_key": "Youtube"
		}`)

		r := &Resolver{YtDlpBin: bin}
		streamURL, headers, err := r.ResolveStream(ctx, "https://www.youtube.com/watch?v=next1234567")
		if err != nil {
			t.Fatalf("ResolveStream error: %v", err)
		}
		if streamURL != "https://rr5.googlevideo.com/videoplayback?itag=251" {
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
			"webpage_url": "https://www.youtube.com/watch?v=hls12345678",
			"url": "https://manifest.googlevideo.com/playlist.m3u8",
			"protocol": "m3u8_native",
			"extractor_key": "Youtube"
		}`)

		r := &Resolver{YtDlpBin: bin}
		if _, _, err := r.ResolveStream(ctx, "https://www.youtube.com/watch?v=hls12345678"); err == nil {
			t.Fatalf("expected error when no direct HTTP stream URL exists")
		}
	})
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
