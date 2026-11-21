package spotify

import (
	"context"
	"fmt"
	"log/slog"

	librespot "github.com/devgianlu/go-librespot"
)

// SlogAdapter bridges go-librespot's Logger interface to Go's standard slog.Logger.
type SlogAdapter struct {
	log *slog.Logger
}

// NewSlogAdapter wraps a slog.Logger for go-librespot.
func NewSlogAdapter(log *slog.Logger) librespot.Logger {
	if log == nil {
		log = slog.Default()
	}
	return &SlogAdapter{log: log.With("component", "spotify")}
}

func (l *SlogAdapter) Tracef(format string, args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelDebug-4) {
		l.log.Log(ctx, slog.LevelDebug-4, fmt.Sprintf(format, args...))
	}
}

func (l *SlogAdapter) Debugf(format string, args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelDebug) {
		l.log.Debug(fmt.Sprintf(format, args...))
	}
}

func (l *SlogAdapter) Infof(format string, args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelInfo) {
		l.log.Info(fmt.Sprintf(format, args...))
	}
}

func (l *SlogAdapter) Warnf(format string, args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelWarn) {
		l.log.Warn(fmt.Sprintf(format, args...))
	}
}

func (l *SlogAdapter) Errorf(format string, args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelError) {
		l.log.Error(fmt.Sprintf(format, args...))
	}
}

func (l *SlogAdapter) Trace(args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelDebug-4) {
		l.log.Log(ctx, slog.LevelDebug-4, fmt.Sprint(args...))
	}
}

func (l *SlogAdapter) Debug(args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelDebug) {
		l.log.Debug(fmt.Sprint(args...))
	}
}

func (l *SlogAdapter) Info(args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelInfo) {
		l.log.Info(fmt.Sprint(args...))
	}
}

func (l *SlogAdapter) Warn(args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelWarn) {
		l.log.Warn(fmt.Sprint(args...))
	}
}

func (l *SlogAdapter) Error(args ...interface{}) {
	ctx := context.Background()
	if l.log.Enabled(ctx, slog.LevelError) {
		l.log.Error(fmt.Sprint(args...))
	}
}

func (l *SlogAdapter) WithField(key string, value interface{}) librespot.Logger {
	return &SlogAdapter{log: l.log.With(key, value)}
}

func (l *SlogAdapter) WithError(err error) librespot.Logger {
	return &SlogAdapter{log: l.log.With("err", err)}
}
