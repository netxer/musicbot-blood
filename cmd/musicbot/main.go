package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"musicbot/internal/audio"
	"musicbot/internal/config"
	"musicbot/internal/discordbot"
	"musicbot/internal/spotify"
)

func main() {
	os.Exit(run())
}

func run() int {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("configuration error", slog.Any("err", err))
		return 1
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Create and open the FIFO reader before go-librespot starts so pipe output always has a reader.
	pipeline, err := audio.NewPipeline(cfg.AudioPipePath, log)
	if err != nil {
		log.Error("failed to initialize audio pipeline", slog.Any("err", err))
		return 1
	}
	defer func() {
		if err := pipeline.Close(); err != nil {
			log.Warn("audio pipeline close error", slog.Any("err", err))
		}
	}()

	sp, err := spotify.NewService(cfg, log)
	if err != nil {
		log.Error("failed to initialize Spotify Connect receiver", slog.Any("err", err))
		return 1
	}

	discordBot, err := discordbot.New(cfg, sp, pipeline, log)
	if err != nil {
		log.Error("failed to initialize Discord bot", slog.Any("err", err))
		_ = sp.Close()
		return 1
	}

	spCtx, spCancel := context.WithCancel(context.Background())
	defer spCancel()

	spErrCh := make(chan error, 1)
	go func() {
		spErrCh <- sp.Run(spCtx)
	}()

	startCtx, startCancel := context.WithTimeout(sigCtx, 15*time.Second)
	err = discordBot.Start(startCtx)
	startCancel()
	if err != nil {
		log.Error("failed to start Discord bot", slog.Any("err", err))
		spCancel()
		_ = sp.Close()
		<-spErrCh
		return 1
	}

	log.Info(
		"musicbot is running",
		slog.String("spotify_device", cfg.SpotifyDeviceName),
		slog.Int("guild_allowlist_count", len(cfg.GuildIDs)),
	)

	exitCode := 0
	select {
	case <-sigCtx.Done():
		log.Info("shutdown signal received")
	case err := <-spErrCh:
		if err != nil {
			log.Error("Spotify Connect receiver exited unexpectedly", slog.Any("err", err))
			exitCode = 1
		} else {
			log.Info("Spotify Connect receiver stopped")
		}
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	// Disconnect voice and pause Spotify before closing go-librespot's session.
	discordBot.Close(shutdownCtx)
	spCancel()
	if err := sp.Close(); err != nil {
		log.Warn("Spotify Connect close error", slog.Any("err", err))
	}

	select {
	case <-spErrCh:
	case <-time.After(3 * time.Second):
	}

	return exitCode
}
