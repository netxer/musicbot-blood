//go:build !windows

package spotify

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"musicbot/internal/audio"
	"musicbot/internal/config"
)

type trackingReadCloser struct {
	closed atomic.Bool
}

func (r *trackingReadCloser) Read(_ []byte) (int, error) {
	return 0, io.EOF
}

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

func TestWebSDKSession_IsAudioOnlyFalse(t *testing.T) {
	sess := newTestWebSDKSession("")
	if sess.IsAudioOnly() {
		t.Fatal("expected websdkSession.IsAudioOnly() == false")
	}
}

func TestManagerImpl_StartAudioOnlySession_LifecycleAndCleanup(t *testing.T) {
	mgr := &ManagerImpl{
		cfg: &config.Config{SpotifyInitialVolume: 65},
		log: slog.New(slog.DiscardHandler),
	}
	var _ AudioOnlyManager = mgr

	t.Run("success", func(t *testing.T) {
		var createdSink string
		var unloadedID int
		sess, err := mgr.startAudioOnlySessionWith(
			context.Background(),
			"guild-123!",
			func(_ context.Context, sinkName string) (int, error) {
				createdSink = sinkName
				return 77, nil
			},
			func(sinkName string) (io.ReadCloser, error) {
				if sinkName != createdSink {
					t.Fatalf("capture sink %q != created sink %q", sinkName, createdSink)
				}
				return &trackingReadCloser{}, nil
			},
			func(r io.ReadCloser, _ *slog.Logger) (*audio.Pipeline, error) {
				_ = r.Close()
				return nil, nil
			},
			func(_ context.Context, id int) error {
				unloadedID = id
				return nil
			},
		)
		if err != nil {
			t.Fatalf("startAudioOnlySessionWith error: %v", err)
		}
		if !strings.HasPrefix(createdSink, "mb_ao_guild123_") {
			t.Fatalf("unexpected sink name %q", createdSink)
		}

		aoSess, ok := sess.(*audioOnlySession)
		if !ok {
			t.Fatalf("expected *audioOnlySession, got %T", sess)
		}
		if !aoSess.IsAudioOnly() || aoSess.PulseSinkName() != createdSink {
			t.Fatalf("unexpected audio-only session metadata: audioOnly=%v sink=%q", aoSess.IsAudioOnly(), aoSess.PulseSinkName())
		}
		st, err := aoSess.Status(context.Background())
		if err != nil || st.Volume != 65 {
			t.Fatalf("Status = (%+v, %v), want volume 65", st, err)
		}
		if err := aoSess.Close(context.Background()); err != nil {
			t.Fatalf("Close error: %v", err)
		}
		if unloadedID != 77 {
			t.Fatalf("unloadedID = %d, want 77", unloadedID)
		}
	})

	t.Run("capture_error_unloads_sink", func(t *testing.T) {
		var unloadedID int
		wantErr := errors.New("parec failed")
		_, err := mgr.startAudioOnlySessionWith(
			context.Background(),
			"guild-cap-err",
			func(_ context.Context, _ string) (int, error) { return 88, nil },
			func(_ string) (io.ReadCloser, error) { return nil, wantErr },
			func(_ io.ReadCloser, _ *slog.Logger) (*audio.Pipeline, error) {
				t.Fatal("newPipeline should not be called on capture error")
				return nil, nil
			},
			func(_ context.Context, id int) error {
				unloadedID = id
				return nil
			},
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if unloadedID != 88 {
			t.Fatalf("expected sink 88 to be unloaded on capture failure, got %d", unloadedID)
		}
	})

	t.Run("pipeline_error_closes_capture_and_unloads_sink", func(t *testing.T) {
		var unloadedID int
		capRC := &trackingReadCloser{}
		wantErr := errors.New("opus init failed")
		_, err := mgr.startAudioOnlySessionWith(
			context.Background(),
			"guild-pipe-err",
			func(_ context.Context, _ string) (int, error) { return 99, nil },
			func(_ string) (io.ReadCloser, error) { return capRC, nil },
			func(_ io.ReadCloser, _ *slog.Logger) (*audio.Pipeline, error) { return nil, wantErr },
			func(_ context.Context, id int) error {
				unloadedID = id
				return nil
			},
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if !capRC.closed.Load() {
			t.Fatal("expected capture reader to be closed on pipeline failure")
		}
		if unloadedID != 99 {
			t.Fatalf("expected sink 99 to be unloaded on pipeline failure, got %d", unloadedID)
		}
	})
}
