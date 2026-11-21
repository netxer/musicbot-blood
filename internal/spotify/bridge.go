//go:build !windows

package spotify

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/devgianlu/go-librespot/daemon"
)

var errBridgeClosed = errors.New("spotify bridge is closed")

// Bridge implements go-librespot's daemon.ApiServer in-process so the Discord bot
// can send playback commands, query status, and observe device_auth pairing codes
// without exposing an HTTP server.
type Bridge struct {
	log      *slog.Logger
	requests chan daemon.ApiRequest
	authCode atomic.Pointer[daemon.ApiDeviceAuth]

	readyCh   chan struct{}
	readyOnce sync.Once

	authReqCh   chan struct{}
	authReqOnce sync.Once

	done      chan struct{}
	closeOnce sync.Once
}

// NewBridge initializes an in-process ApiServer bridge.
func NewBridge(log *slog.Logger) *Bridge {
	if log == nil {
		log = slog.Default()
	}
	return &Bridge{
		log:       log.With("component", "spotify-bridge"),
		requests:  make(chan daemon.ApiRequest, 16),
		readyCh:   make(chan struct{}),
		authReqCh: make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// Emit receives player lifecycle events from go-librespot.
func (b *Bridge) Emit(ev *daemon.ApiEvent) {
	if ev == nil {
		return
	}
	switch ev.Type {
	case daemon.ApiEventTypePlaybackReady:
		b.readyOnce.Do(func() { close(b.readyCh) })
		b.log.Info("spotify player event", slog.String("event", string(ev.Type)))
	case daemon.ApiEventTypeActive,
		daemon.ApiEventTypeInactive,
		daemon.ApiEventTypePlaying,
		daemon.ApiEventTypePaused,
		daemon.ApiEventTypeStopped:
		b.log.Info("spotify player event", slog.String("event", string(ev.Type)))
	case daemon.ApiEventTypePlaybackError:
		b.log.Warn("spotify playback error", slog.Any("data", ev.Data))
	default:
		b.log.Debug("spotify event", slog.String("event", string(ev.Type)))
	}
}

// Receive exposes the request channel read by go-librespot's daemon loop.
func (b *Bridge) Receive() <-chan daemon.ApiRequest {
	return b.requests
}

// SetAuthCode records or clears the active Spotify Device Auth pairing code.
func (b *Bridge) SetAuthCode(auth *daemon.ApiDeviceAuth) {
	b.authCode.Store(auth)
	if auth == nil {
		b.log.Info("spotify device pairing code cleared (authenticated)")
		return
	}
	b.authReqOnce.Do(func() { close(b.authReqCh) })
	b.log.Warn(
		"Spotify login required: visit pairing URL and enter code (or run /status in Discord)",
		slog.String("url", auth.Url),
		slog.String("code", auth.Code),
		slog.Time("expires_at", auth.ExpiresAt),
	)
}

// Ready is closed once go-librespot emits ApiEventTypePlaybackReady.
func (b *Bridge) Ready() <-chan struct{} {
	return b.readyCh
}

// AuthRequired is closed if go-librespot requests interactive/device authentication.
func (b *Bridge) AuthRequired() <-chan struct{} {
	return b.authReqCh
}

// AuthCode returns the pending Device Auth payload, or nil if authenticated/idle.
func (b *Bridge) AuthCode() *daemon.ApiDeviceAuth {
	return b.authCode.Load()
}

// Do dispatches a synchronous API request into go-librespot and awaits its reply.
func (b *Bridge) Do(ctx context.Context, reqType daemon.ApiRequestType, data any) (any, error) {
	req, wait := daemon.NewApiRequest(reqType, data)
	select {
	case <-b.done:
		return nil, errBridgeClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case b.requests <- req:
	}

	return wait(ctx)
}

// Close shuts down the bridge cleanly.
func (b *Bridge) Close() error {
	b.closeOnce.Do(func() {
		close(b.done)
	})
	return nil
}
