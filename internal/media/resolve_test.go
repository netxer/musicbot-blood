package media

import (
	"encoding/binary"
	"math"
	"testing"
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

func TestParseYtDlpMetadata(t *testing.T) {
	t.Run("direct youtube video", func(t *testing.T) {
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
	})

	t.Run("ytsearch1 entries wrapper", func(t *testing.T) {
		raw := []byte(`{
			"extractor_key": "YoutubeSearch",
			"entries": [{
				"title": "Around the World",
				"artist": "Daft Punk",
				"duration": 429,
				"webpage_url": "https://www.youtube.com/watch?v=K0HSD_i2DvA",
				"extractor_key": "Youtube"
			}]
		}`)
		got, err := parseYtDlpMetadata(raw, SourceYouTube)
		if err != nil {
			t.Fatalf("parseYtDlpMetadata search error: %v", err)
		}
		if got.Source != SourceYouTube || got.Title != "Around the World" || got.Artist != "Daft Punk" || got.DurationMs != 429000 {
			t.Fatalf("unexpected search track: %+v", got)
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
