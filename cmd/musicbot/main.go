package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"musicbot/internal/config"
	"musicbot/internal/discordbot"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

func main() {
	os.Exit(run())
}

func run() int {
	// Reduce Go GC pause frequency on 20 ms real-time audio goroutines unless explicitly overridden.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(200)
	}

	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("configuration error", slog.Any("err", err))
		return 1
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	stateStore, err := state.Open(filepath.Join(cfg.DataDir, "musicbot.db"))
	if err != nil {
		log.Error("failed to open SQLite session store", slog.Any("err", err))
		return 1
	}
	defer func() {
		if err := stateStore.Close(); err != nil {
			log.Warn("SQLite session store close error", slog.Any("err", err))
		}
	}()

	spManager, err := spotify.NewManager(cfg, log)
	if err != nil {
		log.Error("failed to initialize Spotify manager", slog.Any("err", err))
		return 1
	}
	defer func() {
		if err := spManager.Close(); err != nil {
			log.Warn("spotify manager close error", slog.Any("err", err))
		}
	}()

	discordBot, err := discordbot.New(cfg, spManager, stateStore, log)
	if err != nil {
		log.Error("failed to initialize Discord bot", slog.Any("err", err))
		return 1
	}
	if mm, ok := spManager.(spotify.WebMetricsManager); ok {
		mm.SetMetricsFunc(discordBot.WebMetrics)
	}

	startCtx, startCancel := context.WithTimeout(sigCtx, 15*time.Second)
	err = discordBot.Start(startCtx)
	startCancel()
	if err != nil {
		log.Error("failed to start Discord bot", slog.Any("err", err))
		return 1
	}

	log.Info(
		"musicbot is running",
		slog.String("spotify_device", cfg.SpotifyDeviceName),
		slog.Int("guild_allowlist_count", len(cfg.GuildIDs)),
	)

	<-sigCtx.Done()
	log.Info("shutdown signal received")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	discordBot.Close(shutdownCtx)
	return 0
}
