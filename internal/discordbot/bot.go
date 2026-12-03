package discordbot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/thomas-vilte/dave-go/session"

	"musicbot/internal/audio"
	"musicbot/internal/config"
	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

const (
	voiceConnectTimeout   = 15 * time.Second
	spotifyCallTimeout    = 5 * time.Second
	spotifyQueueTimeout   = 30 * time.Second
	spotifyStartTimeout   = 35 * time.Second
	spotifyResumeTimeout     = 20 * time.Second
	spotifyLinkTimeout       = 20 * time.Second
	emptyLeaveGracePeriod    = 30 * time.Second
	defaultIdleLeaveTimeout  = 2 * time.Minute
	defaultIdleCheckInterval = 5 * time.Second
	stateDBTimeout            = 3 * time.Second
	maxRestoreAge                 = 6 * time.Hour
	lastPlaybackPruneInterval     = time.Hour
	defaultQueResponseDeleteDelay = 5 * time.Second
	spotifyGreenColor             = 0x1DB954
	invitePermissions     = discord.PermissionViewChannel | discord.PermissionConnect | discord.PermissionSpeak
)

// SessionStore persists active per-guild voice/Spotify sessions across restarts.
type SessionStore interface {
	UpsertSession(ctx context.Context, s state.SavedSession) error
	GetSession(ctx context.Context, guildID string) (*state.SavedSession, error)
	UpdateChannel(ctx context.Context, guildID, channelID string) error
	UpdatePlayback(ctx context.Context, guildID string, volume int, contextURI, trackURI string, positionMs int64, wasPlaying bool) error
	DeleteSession(ctx context.Context, guildID string) error
}

type positionStore interface {
	UpdatePosition(ctx context.Context, guildID string, positionMs int64) error
}

// LastPlaybackStore persists the last active track/position when the bot leaves a voice channel (24h TTL).
type LastPlaybackStore interface {
	SaveLastPlayback(ctx context.Context, rec state.LastPlayback) error
	GetLastPlayback(ctx context.Context, guildID string) (*state.LastPlayback, error)
	DeleteLastPlayback(ctx context.Context, guildID string) error
	PruneExpiredLastPlayback(ctx context.Context, now time.Time) (int64, error)
}

// PlayHistoryStore persists and queries recently played songs per server for /history.
type PlayHistoryStore interface {
	RecordPlayHistory(ctx context.Context, item state.PlayHistoryItem) (bool, error)
	ListPlayHistory(ctx context.Context, guildID, query string, limit int) ([]state.PlayHistoryItem, error)
}

type statusMenuRef struct {
	channelID snowflake.ID
	messageID snowflake.ID
	userID    snowflake.ID
}

type audioQualityController interface {
	SetAudioBitrate(bitrate int) error
	AudioBitrate() int
}

// InviteURL returns the Discord OAuth2 URL to add the bot with voice permissions to a server.
func InviteURL(appID snowflake.ID) string {
	return fmt.Sprintf(
		"https://discord.com/oauth2/authorize?client_id=%s&permissions=%d&integration_type=0&scope=bot%%20applications.commands",
		appID,
		uint64(invitePermissions),
	)
}

// Bot manages the Discord gateway, slash commands, per-server voice connections, and Spotify sessions.
type Bot struct {
	cfg       *config.Config
	access    *AccessControl
	spotify   spotify.Manager
	store     SessionStore
	resolver  MediaResolver
	extPlayer MediaPlayer
	ytLink    *media.YouTubeLinkManager
	log       *slog.Logger
	client    *bot.Client
	sessions  *sessionRegistry

	shuttingDown   atomic.Bool
	restoreCtx     context.Context
	restoreCancel  context.CancelFunc
	restoreMu      sync.Mutex
	restoredGuilds map[snowflake.ID]bool

	cmdSyncMu            sync.Mutex
	syncedCommandGuilds  map[snowflake.ID]bool
	syncingCommandGuilds map[snowflake.ID]bool
	globalCommandSetter  func(commands []discord.ApplicationCommandCreate) error
	guildCommandSetter   func(guildID snowflake.ID, commands []discord.ApplicationCommandCreate) error

	emptyLeaveDelay     time.Duration
	idleLeaveTimeout    time.Duration
	idleLeaveConfigured bool
	idleCheckInterval   time.Duration
	leaveTimerMu        sync.Mutex
	leaveTimers     map[snowflake.ID]*time.Timer
	leaveTimerGen   map[snowflake.ID]uint64
	listenerCounter func(guildID, channelID, selfID snowflake.ID) int
	voiceConnector  func(ctx context.Context, guildID, channelID snowflake.ID) (voice.Conn, error)

	sendersMu sync.Mutex
	senders   map[voice.OpusFrameProvider]*monotonicAudioSender

	statusMenuMu       sync.Mutex
	statusMenus        map[snowflake.ID]statusMenuRef
	lastMenuSpotKey    map[snowflake.ID]string
	statusMenuUpdater  func(channelID, messageID snowflake.ID, update discord.MessageUpdate) error
	queDeleteDelay     time.Duration
	interactionDeleter func(token string) error

	opMu sync.Mutex // serializes voice/Spotify session lifecycle transitions

	startedAt time.Time
}

// New creates a configured DisGo bot with DAVE E2EE voice support and caches enabled.
func New(cfg *config.Config, spManager spotify.Manager, store SessionStore, log *slog.Logger) (*Bot, error) {
	if log == nil {
		log = slog.Default()
	}
	restoreCtx, restoreCancel := context.WithCancel(context.Background())
	cookiesPath := ""
	if cfg.DataDir != "" {
		cookiesPath = filepath.Join(cfg.DataDir, "cookies.txt")
	}
	ytCookieStore := newStateYouTubeCookieAdapter(store)
	resolver := media.NewResolverWithOptions(cookiesPath, cfg.YouTubeBackend, ytCookieStore)
	pulsePlayer := media.NewPulsePlayer(cookiesPath, log)
	pulsePlayer.CookieLookup = ytCookieStore
	browserPlayer := media.NewYouTubeBrowserPlayer(media.YouTubeBrowserConfig{
		ChromeBin:     cfg.ChromeBin,
		ChromeDisplay: cfg.ChromeDisplay,
		IdleTimeout:   cfg.YouTubeChromeIdleTimeout,
		CookieLookup:  ytCookieStore,
		Log:           log,
	})
	hybridPlayer := media.NewHybridPlayer(cfg.YouTubeBackend, pulsePlayer, browserPlayer, log)

	var ytLinkMgr *media.YouTubeLinkManager
	if ytCookieStore != nil {
		ytLinkMgr = media.NewYouTubeLinkManager(media.YouTubeLinkConfig{
			ChromeBin:     cfg.ChromeBin,
			ChromeDisplay: cfg.ChromeDisplay,
			PublicBaseURL: cfg.PublicBaseURL,
			DeviceName:    cfg.SpotifyDeviceName,
			Store:         ytCookieStore,
			OnUnlink:      hybridPlayer.ClearUserCookies,
			Log:           log,
		})
		if spYT, ok := spManager.(spotify.YouTubeLinkHandlerManager); ok && spYT != nil {
			spYT.SetYouTubeLinkHandler(ytLinkMgr)
		}
	}

	b := &Bot{
		cfg:                  cfg,
		access:               NewAccessControl(cfg.GuildIDs, cfg.AllowedUserIDs, cfg.AllowedRoleIDs),
		spotify:              spManager,
		store:                store,
		resolver:             resolver,
		extPlayer:            hybridPlayer,
		ytLink:               ytLinkMgr,
		log:                  log.With("component", "discordbot"),
		sessions:             newSessionRegistry(),
		restoreCtx:           restoreCtx,
		restoreCancel:        restoreCancel,
		restoredGuilds:       make(map[snowflake.ID]bool),
		syncedCommandGuilds:  make(map[snowflake.ID]bool),
		syncingCommandGuilds: make(map[snowflake.ID]bool),
		emptyLeaveDelay:      emptyLeaveGracePeriod,
		idleLeaveTimeout:     cfg.IdleLeaveTimeout,
		idleLeaveConfigured:  true,
		idleCheckInterval:    defaultIdleCheckInterval,
		leaveTimers:          make(map[snowflake.ID]*time.Timer),
		leaveTimerGen:        make(map[snowflake.ID]uint64),
		senders:              make(map[voice.OpusFrameProvider]*monotonicAudioSender),
		statusMenus:          make(map[snowflake.ID]statusMenuRef),
		lastMenuSpotKey:      make(map[snowflake.ID]string),
		queDeleteDelay:       defaultQueResponseDeleteDelay,
		startedAt:            time.Now(),
	}

	client, err := disgo.New(cfg.DiscordToken,
		bot.WithLogger(log),
		bot.WithGatewayConfigOpts(
			gateway.WithIntents(gateway.IntentGuilds, gateway.IntentGuildVoiceStates),
		),
		bot.WithCacheConfigOpts(
			cache.WithCaches(cache.FlagGuilds, cache.FlagVoiceStates, cache.FlagChannels, cache.FlagMembers),
		),
		bot.WithVoiceManagerConfigOpts(
			voice.WithDaveSessionCreateFunc(session.CreateFunc()),
			voice.WithConnConfigOpts(
				voice.WithConnAudioSenderCreateFunc(b.createAudioSender),
				voice.WithUDPConnConfigOpts(
					voice.WithUDPConnDialer(&net.Dialer{
						Timeout: 5 * time.Second,
						Control: voiceUDPSockControl,
					}),
				),
			),
		),
		bot.WithEventListenerFunc(b.onGuildReady),
		bot.WithEventListenerFunc(b.onGuildJoin),
		bot.WithEventListenerFunc(b.onApplicationCommand),
		bot.WithEventListenerFunc(b.onComponentInteraction),
		bot.WithEventListenerFunc(b.onVoiceStateUpdate),
		bot.WithEventListenerFunc(b.onGuildChannelUpdate),
	)
	if err != nil {
		restoreCancel()
		return nil, fmt.Errorf("create discord client: %w", err)
	}
	b.client = client
	return b, nil
}

// Start opens the Discord gateway connection and registers slash commands.
func (b *Bot) Start(ctx context.Context) error {
	if err := b.client.OpenGateway(ctx); err != nil {
		return fmt.Errorf("open discord gateway: %w", err)
	}
	if err := b.registerCommands(); err != nil {
		return fmt.Errorf("register slash commands: %w", err)
	}
	go b.runLastPlaybackPruner()
	b.log.Info("add bot to a Discord server", slog.String("invite_url", b.InviteURL()))
	return nil
}

func (b *Bot) runLastPlaybackPruner() {
	lpStore, ok := b.store.(LastPlaybackStore)
	if !ok || lpStore == nil || b.restoreCtx == nil {
		return
	}
	ticker := time.NewTicker(lastPlaybackPruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-b.restoreCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(b.restoreCtx, stateDBTimeout)
			_, _ = lpStore.PruneExpiredLastPlayback(ctx, time.Now().UTC())
			cancel()
		}
	}
}

// InviteURL returns the OAuth2 invite link for this bot's Discord application ID.
func (b *Bot) InviteURL() string {
	if b == nil || b.client == nil || b.client.ApplicationID == 0 {
		return ""
	}
	return InviteURL(b.client.ApplicationID)
}

type metricsStore interface {
	GetTotalSongsPlayed(ctx context.Context) (int64, error)
}

// WebMetrics returns a snapshot of live bot metrics for the public landing page.
func (b *Bot) WebMetrics() spotify.WebMetrics {
	var m spotify.WebMetrics
	if b.client != nil && b.client.Caches != nil {
		m.Servers = b.client.Caches.GuildsLen()
	}
	if b.sessions != nil {
		m.ActiveSessions = b.sessions.Count()
	}
	if !b.startedAt.IsZero() {
		m.Uptime = time.Since(b.startedAt)
	}
	if b.cfg == nil || len(b.cfg.GuildIDs) == 0 {
		m.InviteURL = b.InviteURL()
	}
	if ms, ok := b.store.(metricsStore); ok && ms != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if total, err := ms.GetTotalSongsPlayed(ctx); err == nil {
			m.SongsPlayed = total
		}
	}
	return m
}

// Close persists active voice/Spotify snapshots, disconnects sessions, and closes the Discord client.
func (b *Bot) Close(ctx context.Context) {
	b.shuttingDown.Store(true)
	b.cancelAllEmptyLeaves()
	if b.restoreCancel != nil {
		b.restoreCancel()
	}

	b.opMu.Lock()
	for _, sess := range b.sessions.PopAll() {
		b.saveSessionSnapshotForShutdown(sess)
		b.teardownSession(ctx, sess, "bot shutting down")
	}
	b.opMu.Unlock()

	if b.ytLink != nil {
		_ = b.ytLink.Close()
	}
	if closer, ok := b.extPlayer.(io.Closer); ok && closer != nil {
		_ = closer.Close()
	}

	b.client.Close(ctx)
}

func slashCommands() []discord.ApplicationCommandCreate {
	minVol := 0
	maxVol := 100
	minBenchCount := 1
	maxBenchCount := 10
	minHistoryLimit := 1
	maxHistoryLimit := 25
	minQueuePos := 1
	return []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "link",
			Description: "Get a private link to connect your personal Spotify account",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "callback_url",
					Description: "Optional: paste the redirected callback URL if linking from another device",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "unlink",
			Description: "Disconnect and delete your saved Spotify account credentials",
		},
		discord.SlashCommandCreate{
			Name:        "ytlink",
			Description: "Link your YouTube session cookies into SQLite (live browser login or cookies.txt upload)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionAttachment{
					Name:        "cookies_file",
					Description: "Optional: upload a Netscape cookies.txt directly into SQLite instead of interactive login",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "ytunlink",
			Description: "Delete your saved YouTube session cookies from SQLite",
		},
		discord.SlashCommandCreate{
			Name:        "join",
			Description: "Join your voice channel (Spotify if linked, or YouTube/SoundCloud mode)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionBool{
					Name:        "force",
					Description: "Switch host, upgrade to Spotify, or move your active stream from another server",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "rejoin",
			Description: "Rejoin your voice channel and resume the last song played before leaving (kept 24h)",
		},
		discord.SlashCommandCreate{
			Name:        "leave",
			Description: "Leave this server's voice channel and end the active playback session",
		},
		discord.SlashCommandCreate{
			Name:        "que",
			Description: "Add a Spotify, YouTube, or SoundCloud song/playlist (or search query) to the queue",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "song",
					Description: "Spotify, YouTube, or SoundCloud URL/playlist, or a YouTube search query",
					Required:    true,
				},
				discord.ApplicationCommandOptionBool{
					Name:        "play_next",
					Description: "Insert at the front of the queue so it plays next",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "queue",
			Description: "View the currently playing song and upcoming queue",
		},
		discord.SlashCommandCreate{
			Name:        "history",
			Description: "Show recently played songs in this server (with optional search filter)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "query",
					Description: "Optional: filter by song title or artist name",
					Required:    false,
				},
				discord.ApplicationCommandOptionInt{
					Name:        "limit",
					Description: "Number of recent songs to show (1-25, default 10)",
					Required:    false,
					MinValue:    &minHistoryLimit,
					MaxValue:    &maxHistoryLimit,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "remove",
			Description: "Remove a song from the queue by its position number",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        "position",
					Description: "Queue position number from /queue (starting at 1)",
					Required:    true,
					MinValue:    &minQueuePos,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "move",
			Description: "Reorder a queued song from one position to another",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        "from",
					Description: "Current 1-based queue position from /queue",
					Required:    true,
					MinValue:    &minQueuePos,
				},
				discord.ApplicationCommandOptionInt{
					Name:        "to",
					Description: "Target 1-based queue position",
					Required:    true,
					MinValue:    &minQueuePos,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "shuffle",
			Description: "Randomly shuffle all upcoming songs in this server's queue",
		},
		discord.SlashCommandCreate{
			Name:        "clear",
			Description: "Clear all upcoming songs from the queue",
		},
		discord.SlashCommandCreate{
			Name:        "pause",
			Description: "Pause the currently playing Spotify, YouTube, or SoundCloud track",
		},
		discord.SlashCommandCreate{
			Name:        "resume",
			Description: "Resume a paused Spotify, YouTube, or SoundCloud track",
		},
		discord.SlashCommandCreate{
			Name:        "seek",
			Description: "Seek within the current track (e.g. 90, 1:30, or 1:02:30)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "position",
					Description: "Target timestamp (seconds like 90, MM:SS like 1:30, or HH:MM:SS)",
					Required:    true,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "next",
			Description: "Skip to the next song",
		},
		discord.SlashCommandCreate{
			Name:        "previous",
			Description: "Go back to the previous song",
		},
		discord.SlashCommandCreate{
			Name:        "volume",
			Description: "Set playback volume for this server (0-100%)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        "percent",
					Description: "Volume percentage (0-100)",
					Required:    true,
					MinValue:    &minVol,
					MaxValue:    &maxVol,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "quality",
			Description: "View or change the bot's Discord audio quality (starts at 510 kbps max)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "level",
					Description: "Opus encoder bitrate preset (applies live mid-song)",
					Required:    false,
					Choices: []discord.ApplicationCommandOptionChoiceString{
						{Name: "Max — 510 kbps (Opus ceiling, default)", Value: "max"},
						{Name: "Ultra — 384 kbps (Discord Boost Lv3)", Value: "ultra"},
						{Name: "Very High — 256 kbps", Value: "very_high"},
						{Name: "High — 128 kbps", Value: "high"},
						{Name: "Standard — 96 kbps", Value: "standard"},
						{Name: "Low — 64 kbps (anti-jitter)", Value: "low"},
					},
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "status",
			Description: "Show this server's playback status and your Spotify link status",
		},
		discord.SlashCommandCreate{
			Name:        "benchmarks",
			Description: "Show recent per-song playback duration, jitter, and CPU benchmarks",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        "count",
					Description: "Number of recent tracks to show (1-10, default 5)",
					Required:    false,
					MinValue:    &minBenchCount,
					MaxValue:    &maxBenchCount,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "invite",
			Description: "Get a link and button to add this bot to a Discord server",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionBool{
					Name:        "public",
					Description: "Post the invite link visibly in this channel (default: only visible to you)",
					Required:    false,
				},
			},
		},
	}
}

func (b *Bot) setGlobalCommands(commands []discord.ApplicationCommandCreate) error {
	if b.globalCommandSetter != nil {
		return b.globalCommandSetter(commands)
	}
	_, err := b.client.Rest.SetGlobalCommands(b.client.ApplicationID, commands)
	return err
}

func (b *Bot) setGuildCommands(guildID snowflake.ID, commands []discord.ApplicationCommandCreate) error {
	if b.guildCommandSetter != nil {
		return b.guildCommandSetter(guildID, commands)
	}
	_, err := b.client.Rest.SetGuildCommands(b.client.ApplicationID, guildID, commands)
	return err
}

func (b *Bot) registerCommands() error {
	// Clear global commands so clients don't keep stale/duplicate cached definitions;
	// commands are synced per-guild on GuildReady / GuildJoin (and upfront for configured GuildIDs).
	if err := b.setGlobalCommands([]discord.ApplicationCommandCreate{}); err != nil {
		return fmt.Errorf("clear global commands: %w", err)
	}
	if b.log != nil {
		b.log.Info("cleared global slash commands; using per-guild command sync")
	}

	if b.cfg != nil && len(b.cfg.GuildIDs) > 0 {
		for _, gid := range b.cfg.GuildIDs {
			if err := b.syncGuildCommands(gid, false); err != nil {
				return fmt.Errorf("set guild commands for %s: %w", gid, err)
			}
		}
		if b.log != nil {
			b.log.Info("registered configured guild slash commands", slog.Int("guild_count", len(b.cfg.GuildIDs)))
		}
	}
	return nil
}

func (b *Bot) syncGuildCommands(guildID snowflake.ID, force bool) error {
	if b.shuttingDown.Load() {
		return nil
	}

	b.cmdSyncMu.Lock()
	if b.syncedCommandGuilds == nil {
		b.syncedCommandGuilds = make(map[snowflake.ID]bool)
	}
	if b.syncingCommandGuilds == nil {
		b.syncingCommandGuilds = make(map[snowflake.ID]bool)
	}
	if b.syncingCommandGuilds[guildID] || (!force && b.syncedCommandGuilds[guildID]) {
		b.cmdSyncMu.Unlock()
		return nil
	}
	b.syncingCommandGuilds[guildID] = true
	b.cmdSyncMu.Unlock()

	allowed := b.access == nil || b.access.IsGuildAllowed(guildID)
	commands := []discord.ApplicationCommandCreate{}
	if allowed {
		commands = slashCommands()
	}

	err := b.setGuildCommands(guildID, commands)

	b.cmdSyncMu.Lock()
	delete(b.syncingCommandGuilds, guildID)
	if err == nil {
		b.syncedCommandGuilds[guildID] = true
	}
	b.cmdSyncMu.Unlock()

	if err != nil {
		if b.log != nil {
			b.log.Warn("failed to sync guild slash commands",
				slog.String("guild_id", guildID.String()),
				slog.Any("err", err),
			)
		}
		return err
	}
	if b.log != nil {
		b.log.Info("synced guild slash commands",
			slog.String("guild_id", guildID.String()),
			slog.Bool("allowed", allowed),
			slog.Int("command_count", len(commands)),
		)
	}
	return nil
}

func (b *Bot) onApplicationCommand(e *events.ApplicationCommandInteractionCreate) {
	if e.Data.Type() != discord.ApplicationCommandTypeSlash {
		return
	}
	guildIDPtr := e.GuildID()
	if guildIDPtr == nil {
		b.replyEphemeral(e, "This bot can only be used inside a server.")
		return
	}
	guildID := *guildIDPtr
	if !b.access.IsGuildAllowed(guildID) {
		b.replyEphemeral(e, "This bot is not enabled for this server.")
		return
	}

	var roleIDs []snowflake.ID
	var perms discord.Permissions
	if member := e.Member(); member != nil {
		roleIDs = member.RoleIDs
		perms = member.Permissions
	}
	userID := e.User().ID

	switch e.SlashCommandInteractionData().CommandName() {
	case "link":
		go b.handleLink(e, userID, roleIDs)
	case "unlink":
		go b.handleUnlink(e, userID, roleIDs)
	case "ytlink":
		go b.handleYTLink(e, userID, roleIDs)
	case "ytunlink":
		go b.handleYTUnlink(e, userID, roleIDs)
	case "join":
		go b.handleJoin(e, guildID, userID, roleIDs, perms)
	case "rejoin":
		go b.handleRejoin(e, guildID, userID, roleIDs)
	case "leave":
		go b.handleLeave(e, guildID, userID, roleIDs)
	case "que":
		go b.handleQue(e, guildID, userID, roleIDs)
	case "queue":
		go b.handleQueue(e, guildID, userID, roleIDs)
	case "history":
		go b.handleHistory(e, guildID, userID, roleIDs)
	case "remove":
		go b.handleRemove(e, guildID, userID, roleIDs)
	case "move":
		go b.handleMove(e, guildID, userID, roleIDs)
	case "shuffle":
		go b.handleShuffle(e, guildID, userID, roleIDs)
	case "clear":
		go b.handleClear(e, guildID, userID, roleIDs)
	case "pause":
		go b.handlePause(e, guildID, userID, roleIDs)
	case "resume":
		go b.handleResume(e, guildID, userID, roleIDs)
	case "seek":
		go b.handleSeek(e, guildID, userID, roleIDs)
	case "next":
		go b.handleNext(e, guildID, userID, roleIDs)
	case "previous":
		go b.handlePrevious(e, guildID, userID, roleIDs)
	case "volume":
		go b.handleVolume(e, guildID, userID, roleIDs)
	case "status":
		go b.handleStatus(e, guildID, userID)
	case "quality":
		go b.handleQuality(e, guildID, userID, roleIDs)
	case "benchmarks":
		go b.handleBenchmarks(e, guildID, userID, roleIDs)
	case "invite":
		go b.handleInvite(e, userID, roleIDs)
	}
}

func (b *Bot) handleLink(
	e *events.ApplicationCommandInteractionCreate,
	userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	if err := e.DeferCreateMessage(true); err != nil {
		b.log.Warn("failed to defer /link interaction", slog.Any("err", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyLinkTimeout)
	defer cancel()

	if callbackURL := strings.TrimSpace(e.SlashCommandInteractionData().String("callback_url")); callbackURL != "" {
		username, err := b.spotify.CompleteLinkFromURL(ctx, userID.String(), callbackURL)
		if err != nil {
			if errors.Is(err, spotify.ErrPremiumRequired) {
				b.updateDeferredText(e, "Spotify linking failed: an active **Spotify Premium** subscription is required.\nRun `/link` again with a Premium account.")
				return
			}
			b.updateDeferredText(e, fmt.Sprintf("Could not complete Spotify linking: %v", err))
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("Spotify account linked (**%s**)! Join a voice channel and run `/join` to start listening.", username))
		return
	}

	res, err := b.spotify.StartLink(ctx, userID.String())
	if err != nil {
		if errors.Is(err, spotify.ErrAlreadyLinked) {
			b.updateDeferredText(e, "Your Spotify account is already linked. Run `/join` in a voice channel to listen, or `/unlink` to switch accounts.")
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("Could not start Spotify linking: %v", err))
		return
	}

	if res.Prompt == nil {
		go b.watchLinkCompletion(e.Token(), res)
		b.updateDeferredText(e, "Completing Spotify login...")
		return
	}

	embed := discord.Embed{
		Title: "Link Your Spotify Account",
		Description: fmt.Sprintf(
			"[Click here to authorize Spotify](%s)\nExpires <t:%d:R>.\n\nIf you open the link on another device and your browser redirects to `127.0.0.1`, copy the full URL from your browser's address bar and run `/link callback_url:<url>`.\n\nOnly you can see this message.",
			res.Prompt.URL,
			res.Prompt.ExpiresAt.Unix(),
		),
		Color: spotifyGreenColor,
	}
	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}); err != nil {
		b.log.Warn("failed to update /link prompt", slog.Any("err", err))
	}

	go b.watchLinkCompletion(e.Token(), res)
}

func (b *Bot) watchLinkCompletion(interactionToken string, res *spotify.LinkResult) {
	<-res.Done
	username, err := res.Result()

	var msg string
	switch {
	case err == nil:
		msg = fmt.Sprintf("Spotify account linked (**%s**)! Join a voice channel and run `/join` to start listening.", username)
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, spotify.ErrPremiumRequired):
		msg = "Spotify linking failed: an active **Spotify Premium** subscription is required.\nRun `/link` again with a Premium account."
	default:
		msg = fmt.Sprintf("Spotify pairing did not complete: %v\nRun `/link` again to get a new link.", err)
	}

	emptyEmbeds := []discord.Embed{}
	if _, editErr := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, interactionToken, discord.MessageUpdate{
		Content: &msg,
		Embeds:  &emptyEmbeds,
	}); editErr != nil {
		b.log.Debug("could not update ephemeral /link completion message", slog.Any("err", editErr))
	}
}

func (b *Bot) handleUnlink(
	e *events.ApplicationCommandInteractionCreate,
	userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	if err := e.DeferCreateMessage(true); err != nil {
		b.log.Warn("failed to defer /unlink interaction", slog.Any("err", err))
		return
	}

	b.opMu.Lock()
	defer b.opMu.Unlock()

	if sess, ok := b.sessions.PopByUser(userID); ok {
		b.cancelEmptyLeave(sess.guildID)
		b.deleteSavedSession(sess.guildID)
		ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		b.teardownSession(ctx, sess, "user ran /unlink")
		cancel()
	}

	if err := b.spotify.Unlink(userID.String()); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Failed to unlink Spotify account: %v", err))
		return
	}
	b.updateDeferredText(e, "Your Spotify account has been unlinked and your saved credentials were deleted. Run `/link` anytime to reconnect.")
}

func (b *Bot) resolveJoinMode(userID string) (audioOnly bool, err error) {
	ls, err := b.spotify.LinkStatus(userID)
	if err != nil {
		return false, err
	}
	if ls.Linked {
		return false, nil
	}
	if _, ok := b.spotify.(spotify.AudioOnlyManager); ok {
		return true, nil
	}
	return false, spotify.ErrNotLinked
}

func (b *Bot) openVoiceConnection(ctx context.Context, guildID, channelID snowflake.ID) (voice.Conn, error) {
	if b.voiceConnector != nil {
		return b.voiceConnector(ctx, guildID, channelID)
	}
	conn := b.client.VoiceManager.CreateConn(guildID)
	if err := conn.Open(ctx, channelID, false, true); err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		conn.Close(closeCtx)
		closeCancel()
		return nil, err
	}
	return conn, nil
}

func (b *Bot) handleJoin(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
	perms discord.Permissions,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	vs, ok := b.client.Caches.VoiceState(guildID, userID)
	if !ok || vs.ChannelID == nil {
		b.replyEphemeral(e, "Join a voice channel first, then run `/join`.")
		return
	}
	targetChannelID := *vs.ChannelID

	wantAudioOnly, err := b.resolveJoinMode(userID.String())
	if err != nil {
		if errors.Is(err, spotify.ErrNotLinked) {
			b.replyEphemeral(e, "You haven't linked Spotify yet. Run `/link` first to connect your Spotify Premium account.")
			return
		}
		b.replyEphemeral(e, fmt.Sprintf("Could not check your Spotify link status: %v", err))
		return
	}

	force := e.SlashCommandInteractionData().Bool("force")

	if guildSess, hasGuild := b.sessions.GetByGuild(guildID); hasGuild {
		upgradingAudioOnly := guildSess.audioOnly && !wantAudioOnly && force
		if guildSess.ownerUserID == userID && !upgradingAudioOnly {
			if guildSess.channelID == targetChannelID {
				if guildSess.audioOnly && !wantAudioOnly {
					b.replyEphemeral(e, fmt.Sprintf("Already connected to <#%s> in YouTube/SoundCloud mode. Run `/join force:true` to upgrade this session to your linked Spotify account.", targetChannelID))
					return
				}
				b.replyEphemeral(e, fmt.Sprintf("Already connected to <#%s>.", targetChannelID))
				return
			}
		} else if guildSess.ownerUserID != userID {
			if !force {
				if guildSess.audioOnly {
					if !wantAudioOnly {
						b.replyEphemeral(e, fmt.Sprintf("This server already has an active YouTube/SoundCloud session hosted by <@%s>. Run `/join force:true` to upgrade to your Spotify account.", guildSess.ownerUserID))
					} else {
						b.replyEphemeral(e, fmt.Sprintf("This server already has an active YouTube/SoundCloud session hosted by <@%s>. Wait until it ends, or run `/join force:true` to take over.", guildSess.ownerUserID))
					}
					return
				}
				b.replyEphemeral(e, fmt.Sprintf("This server already has an active Spotify session hosted by <@%s>. Wait until it ends, or run `/join force:true` to switch to your Spotify account.", guildSess.ownerUserID))
				return
			}
			if !b.access.CanForceTakeover(userID, roleIDs, perms) {
				b.replyEphemeral(e, "You don't have permission to force-switch another user's session.")
				return
			}
		}
	}

	if !wantAudioOnly {
		if userSess, hasUser := b.sessions.GetByUser(userID); hasUser && userSess.guildID != guildID && !force {
			b.replyEphemeral(e, "Your Spotify account is already streaming in another server. Run `/leave` there first, or run `/join force:true` to move your stream here.")
			return
		}
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /join interaction", slog.Any("err", err))
		return
	}

	b.opMu.Lock()
	defer b.opMu.Unlock()

	wantAudioOnly, err = b.resolveJoinMode(userID.String())
	if err != nil {
		if errors.Is(err, spotify.ErrNotLinked) {
			b.updateDeferredText(e, "You haven't linked Spotify yet. Run `/link` first to connect your Spotify Premium account.")
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("Could not check your Spotify link status: %v", err))
		return
	}

	guildSess, hasGuild := b.sessions.GetByGuild(guildID)
	upgradingAudioOnly := hasGuild && guildSess.audioOnly && !wantAudioOnly && force
	if hasGuild && guildSess.ownerUserID == userID && !upgradingAudioOnly {
		if guildSess.channelID == targetChannelID {
			if guildSess.audioOnly && !wantAudioOnly {
				b.updateDeferredText(e, fmt.Sprintf("Already connected to <#%s> in YouTube/SoundCloud mode. Run `/join force:true` to upgrade this session to your linked Spotify account.", targetChannelID))
				return
			}
			b.updateDeferredText(e, fmt.Sprintf("Already connected to <#%s>.", targetChannelID))
			return
		}
		connectCtx, cancel := context.WithTimeout(context.Background(), voiceConnectTimeout)
		err := guildSess.conn.Open(connectCtx, targetChannelID, false, true)
		cancel()
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Failed to move to <#%s>: %v", targetChannelID, err))
			return
		}
		b.cancelEmptyLeave(guildID)
		b.sessions.UpdateChannel(guildID, targetChannelID)
		b.updateSavedChannel(guildID, targetChannelID)
		b.syncSessionChannelBitrate(targetChannelID, guildSess.spSession)
		b.updateDeferredText(e, fmt.Sprintf("Moved to <#%s>.", targetChannelID))
		return
	}

	if hasGuild && guildSess.ownerUserID != userID {
		if !force {
			if guildSess.audioOnly {
				b.updateDeferredText(e, fmt.Sprintf("This server already has an active YouTube/SoundCloud session hosted by <@%s>. Run `/join force:true` to take over.", guildSess.ownerUserID))
			} else {
				b.updateDeferredText(e, fmt.Sprintf("This server already has an active Spotify session hosted by <@%s>. Wait until it ends, or run `/join force:true` to switch to your Spotify account.", guildSess.ownerUserID))
			}
			return
		}
		if !b.access.CanForceTakeover(userID, roleIDs, perms) {
			b.updateDeferredText(e, "You don't have permission to force-switch another user's session.")
			return
		}
	}

	if !wantAudioOnly {
		if userSess, hasUser := b.sessions.GetByUser(userID); hasUser && userSess.guildID != guildID {
			if !force {
				b.updateDeferredText(e, "Your Spotify account is already streaming in another server. Run `/leave` there first, or run `/join force:true` to move your stream here.")
				return
			}
			if popped, ok := b.sessions.PopByUser(userID); ok {
				b.cancelEmptyLeave(popped.guildID)
				b.deleteSavedSession(popped.guildID)
				closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
				b.teardownSession(closeCtx, popped, "user moved stream to another server")
				cancel()
			}
		}
	}

	if hasGuild {
		if popped, ok := b.sessions.PopByGuild(guildID); ok {
			b.cancelEmptyLeave(popped.guildID)
			b.deleteSavedSession(popped.guildID)
			closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
			reason := "switched server host via /join force"
			if upgradingAudioOnly {
				reason = "upgraded audio-only session to Spotify via /join force"
			}
			b.teardownSession(closeCtx, popped, reason)
			cancel()
		}
	}

	startCtx, startCancel := context.WithTimeout(context.Background(), spotifyStartTimeout)
	var spSess spotify.Session
	if wantAudioOnly {
		aoMgr, ok := b.spotify.(spotify.AudioOnlyManager)
		if !ok {
			startCancel()
			b.updateDeferredText(e, "You haven't linked Spotify yet. Run `/link` first to connect your Spotify Premium account.")
			return
		}
		spSess, err = aoMgr.StartAudioOnlySession(startCtx, guildID.String())
	} else {
		spSess, err = b.spotify.StartSession(startCtx, userID.String(), guildID.String())
	}
	startCancel()
	if err != nil {
		switch {
		case errors.Is(err, spotify.ErrAuthExpired):
			b.updateDeferredText(e, "Your Spotify login expired or was revoked. Run `/unlink` and then `/link` to reconnect.")
		case errors.Is(err, spotify.ErrPremiumRequired):
			b.updateDeferredText(e, "Your Spotify account does not have an active **Spotify Premium** subscription, which is required for playback.")
		case errors.Is(err, spotify.ErrNotLinked):
			b.updateDeferredText(e, "Run `/link` first to connect your Spotify account.")
		default:
			if wantAudioOnly {
				b.updateDeferredText(e, fmt.Sprintf("Failed to start YouTube/SoundCloud audio session: %v", err))
			} else {
				b.updateDeferredText(e, fmt.Sprintf("Failed to start Spotify Connect session: %v", err))
			}
		}
		return
	}

	connectCtx, connectCancel := context.WithTimeout(context.Background(), voiceConnectTimeout)
	conn, err := b.openVoiceConnection(connectCtx, guildID, targetChannelID)
	connectCancel()
	if err != nil {
		b.log.Error("failed to open voice connection", slog.Any("err", err), slog.String("guild_id", guildID.String()), slog.String("channel_id", targetChannelID.String()))
		closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		_ = spSess.Close(closeCtx)
		cancel()
		b.updateDeferredText(e, fmt.Sprintf("Failed to join <#%s>: %v", targetChannelID, err))
		return
	}

	provider := spSess.NewFrameProvider()
	if conn != nil {
		conn.SetOpusFrameProvider(provider)
	}
	b.syncSessionChannelBitrate(targetChannelID, spSess)

	tracker := b.newGuildBenchmarkTracker(guildID, spSess, provider)
	queueCoord := b.newGuildQueueCoordinator(guildID, b.cfg.SpotifyInitialVolume, spSess, tracker)
	b.cancelEmptyLeave(guildID)
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   targetChannelID,
		ownerUserID: userID,
		audioOnly:   wantAudioOnly,
		conn:        conn,
		provider:    provider,
		spSession:   spSess,
		benchmark:   tracker,
		queue:       queueCoord,
	})
	b.saveNewSession(guildID, targetChannelID, userID, b.cfg.SpotifyInitialVolume, wantAudioOnly)
	b.attachSessionHooks(guildID, spSess, tracker, queueCoord)

	if wantAudioOnly {
		b.updateDeferredWithStatusMenu(
			e,
			guildID,
			userID,
			fmt.Sprintf("Joined <#%s> in **YouTube / SoundCloud mode**! Queue songs, playlists, or searches with `/que` (`/link` is optional — link anytime and run `/join force:true` to enable Spotify Connect).", targetChannelID),
		)
		return
	}
	if upgradingAudioOnly {
		b.updateDeferredWithStatusMenu(
			e,
			guildID,
			userID,
			fmt.Sprintf("Upgraded <#%s> to <@%s>'s Spotify! Select **%s** in Spotify to start streaming (YouTube & SoundCloud `/que` continues to work too).", targetChannelID, userID, spSess.DeviceName()),
		)
		return
	}
	b.updateDeferredWithStatusMenu(
		e,
		guildID,
		userID,
		fmt.Sprintf("Joined <#%s> using <@%s>'s Spotify. Select **%s** in Spotify to start streaming.", targetChannelID, userID, spSess.DeviceName()),
	)
}

func (b *Bot) handleRejoin(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	vs, ok := b.client.Caches.VoiceState(guildID, userID)
	if !ok || vs.ChannelID == nil {
		b.replyEphemeral(e, "Join a voice channel first, then run `/rejoin`.")
		return
	}
	targetChannelID := *vs.ChannelID

	if guildSess, hasGuild := b.sessions.GetByGuild(guildID); hasGuild {
		b.replyEphemeral(e, fmt.Sprintf("Already connected to <#%s>. Use `/status` to control playback or `/leave` first.", guildSess.channelID))
		return
	}

	lpStore, ok := b.store.(LastPlaybackStore)
	if !ok || lpStore == nil {
		b.replyEphemeral(e, "Last-playback memory is unavailable. Run `/join` instead.")
		return
	}

	dbCtx, dbCancel := context.WithTimeout(context.Background(), stateDBTimeout)
	last, err := lpStore.GetLastPlayback(dbCtx, guildID.String())
	dbCancel()
	if err != nil {
		b.replyEphemeral(e, fmt.Sprintf("Could not load last playback: %v", err))
		return
	}
	if last == nil || !last.HasTrack() {
		b.replyEphemeral(e, "No recent track to rejoin (last playback is kept for 24 hours). Run `/join` to start a new session.")
		return
	}

	isExternal := last.ExtURL != ""
	var wantAudioOnly bool
	if isExternal {
		wantAudioOnly, err = b.resolveJoinMode(userID.String())
		if err != nil {
			if errors.Is(err, spotify.ErrNotLinked) {
				b.replyEphemeral(e, "You haven't linked Spotify yet. Run `/link` first.")
				return
			}
			b.replyEphemeral(e, fmt.Sprintf("Could not check your Spotify link status: %v", err))
			return
		}
	} else {
		ls, lsErr := b.spotify.LinkStatus(userID.String())
		if lsErr != nil {
			b.replyEphemeral(e, fmt.Sprintf("Could not check your Spotify link status: %v", lsErr))
			return
		}
		if !ls.Linked {
			b.replyEphemeral(e, "The last song was on Spotify — run `/link` to connect your Spotify Premium account, or `/join` for YouTube/SoundCloud mode.")
			return
		}
		if userSess, hasUser := b.sessions.GetByUser(userID); hasUser && userSess.guildID != guildID {
			b.replyEphemeral(e, "Your Spotify account is already streaming in another server. Run `/leave` there first.")
			return
		}
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /rejoin interaction", slog.Any("err", err))
		return
	}

	resumedMsg, err := b.rejoinGuildFromLastPlayback(guildID, targetChannelID, userID, *last, wantAudioOnly)
	if err != nil {
		b.updateDeferredText(e, err.Error())
		return
	}

	b.updateDeferredWithStatusMenu(e, guildID, userID, resumedMsg)
}

func (b *Bot) rejoinGuildFromLastPlayback(
	guildID, targetChannelID, userID snowflake.ID,
	last state.LastPlayback,
	wantAudioOnly bool,
) (string, error) {
	b.opMu.Lock()
	if guildSess, hasGuild := b.sessions.GetByGuild(guildID); hasGuild {
		b.opMu.Unlock()
		return "", fmt.Errorf("Already connected to <#%s>.", guildSess.channelID)
	}
	if !wantAudioOnly {
		if userSess, hasUser := b.sessions.GetByUser(userID); hasUser && userSess.guildID != guildID {
			b.opMu.Unlock()
			return "", fmt.Errorf("Your Spotify account is already streaming in another server. Run `/leave` there first.")
		}
	}

	startCtx, startCancel := context.WithTimeout(context.Background(), spotifyStartTimeout)
	var (
		spSess spotify.Session
		err    error
	)
	if wantAudioOnly {
		aoMgr, ok := b.spotify.(spotify.AudioOnlyManager)
		if !ok {
			startCancel()
			b.opMu.Unlock()
			return "", fmt.Errorf("YouTube/SoundCloud-only mode is unavailable.")
		}
		spSess, err = aoMgr.StartAudioOnlySession(startCtx, guildID.String())
	} else {
		spSess, err = b.spotify.StartSession(startCtx, userID.String(), guildID.String())
	}
	startCancel()
	if err != nil {
		b.opMu.Unlock()
		switch {
		case errors.Is(err, spotify.ErrAuthExpired):
			return "", fmt.Errorf("Your Spotify login expired or was revoked. Run `/unlink` and then `/link` to reconnect.")
		case errors.Is(err, spotify.ErrPremiumRequired):
			return "", fmt.Errorf("Your Spotify account does not have an active **Spotify Premium** subscription, which is required for playback.")
		case errors.Is(err, spotify.ErrNotLinked):
			return "", fmt.Errorf("Run `/link` first to connect your Spotify account.")
		default:
			return "", fmt.Errorf("Failed to start playback session: %v", err)
		}
	}

	connectCtx, connectCancel := context.WithTimeout(context.Background(), voiceConnectTimeout)
	conn, err := b.openVoiceConnection(connectCtx, guildID, targetChannelID)
	connectCancel()
	if err != nil {
		b.opMu.Unlock()
		closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		_ = spSess.Close(closeCtx)
		cancel()
		return "", fmt.Errorf("Failed to join <#%s>: %v", targetChannelID, err)
	}

	provider := spSess.NewFrameProvider()
	if conn != nil {
		conn.SetOpusFrameProvider(provider)
	}
	b.syncSessionChannelBitrate(targetChannelID, spSess)

	initVol := b.cfg.SpotifyInitialVolume
	if last.Volume >= 0 && last.Volume <= 100 {
		initVol = last.Volume
	}
	tracker := b.newGuildBenchmarkTracker(guildID, spSess, provider)
	queueCoord := b.newGuildQueueCoordinator(guildID, initVol, spSess, tracker)
	b.cancelEmptyLeave(guildID)
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   targetChannelID,
		ownerUserID: userID,
		audioOnly:   wantAudioOnly,
		conn:        conn,
		provider:    provider,
		spSession:   spSess,
		benchmark:   tracker,
		queue:       queueCoord,
	})
	b.saveNewSession(guildID, targetChannelID, userID, initVol, wantAudioOnly)
	hasExtResume := last.ExtURL != ""
	shouldResumeSpotify := !wantAudioOnly && !hasExtResume && (last.TrackURI != "" || last.ContextURI != "")
	if !shouldResumeSpotify {
		b.attachSessionHooks(guildID, spSess, tracker, queueCoord)
	}
	b.opMu.Unlock()

	if initVol != b.cfg.SpotifyInitialVolume {
		volCtx, volCancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		_ = spSess.SetVolume(volCtx, initVol)
		volCancel()
	}

	if hasExtResume && queueCoord != nil {
		extCtx, extCancel := context.WithTimeout(context.Background(), spotifyResumeTimeout)
		resumeErr := queueCoord.RestoreExternalPlayback(extCtx, state.SavedSession{
			GuildID:         guildID.String(),
			Volume:          initVol,
			ExtSource:       last.ExtSource,
			ExtURL:          last.ExtURL,
			ExtTitle:        last.ExtTitle,
			ExtArtist:       last.ExtArtist,
			ExtDurationMs:   last.ExtDurationMs,
			ExtThumbnailURL: last.ExtThumbnailURL,
			ExtPositionMs:   last.ExtPositionMs,
			ExtWasPlaying:   true,
			ExtPaused:       false,
		})
		extCancel()
		if resumeErr != nil {
			return fmt.Sprintf("Rejoined <#%s>, but could not resume %s: %v", targetChannelID, formatLastPlaybackDisplay(&last), resumeErr), nil
		}
		return fmt.Sprintf("Rejoined <#%s> and resumed %s.", targetChannelID, formatLastPlaybackDisplay(&last)), nil
	}

	if shouldResumeSpotify {
		resumeCtx, resumeCancel := context.WithTimeout(context.Background(), spotifyResumeTimeout)
		resumeErr := spSess.ResumePlayback(resumeCtx, last.ContextURI, last.TrackURI, last.PositionMs)
		resumeCancel()

		if _, stillActive := b.sessions.GetByGuild(guildID); stillActive && !b.shuttingDown.Load() {
			b.attachSessionHooks(guildID, spSess, tracker, queueCoord)
		}
		if resumeErr != nil {
			return fmt.Sprintf("Rejoined <#%s>, but could not resume %s: %s", targetChannelID, formatLastPlaybackDisplay(&last), formatUserPlaybackError(resumeErr)), nil
		}
		waitCtx, waitCancel := context.WithTimeout(context.Background(), spotifyControlSyncTimeout)
		waitForSpotifyControlSync(waitCtx, spSess, ctrlActionNext, spotifyControlSnapshot{valid: true, stopped: true}, spotifyControlSyncPollInterval)
		waitCancel()
		return fmt.Sprintf("Rejoined <#%s> and resumed %s.", targetChannelID, formatLastPlaybackDisplay(&last)), nil
	}

	return fmt.Sprintf("Rejoined <#%s>.", targetChannelID), nil
}

func (b *Bot) handleLeave(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	if _, ok := b.sessions.GetByGuild(guildID); !ok {
		b.replyEphemeral(e, "I'm not connected to a voice channel in this server.")
		return
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /leave interaction", slog.Any("err", err))
		return
	}

	sess, left := b.leaveGuildSession(guildID, "user ran /leave")
	if !left {
		b.updateDeferredText(e, "No longer connected to a voice channel in this server.")
		return
	}

	if sess.audioOnly {
		b.updateDeferredText(e, "Left the voice channel and ended this server's playback session. Use `/rejoin` within 24 hours to pick up where you left off.")
		return
	}
	b.updateDeferredText(e, "Left the voice channel and disconnected this server's Spotify session. Use `/rejoin` within 24 hours to pick up where you left off.")
}

func (b *Bot) leaveGuildSession(guildID snowflake.ID, reason string) (guildSession, bool) {
	b.opMu.Lock()
	sess, ok := b.sessions.PopByGuild(guildID)
	if !ok {
		b.opMu.Unlock()
		return guildSession{}, false
	}

	b.cancelEmptyLeave(guildID)
	b.saveLastPlaybackBeforeLeave(sess)
	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	b.clearSessionQueue(ctx, guildID, sess.queue)
	b.deleteSavedSession(guildID)
	b.teardownSession(ctx, sess, reason)
	cancel()
	b.opMu.Unlock()

	b.refreshStatusMenuAsync(guildID)
	return sess, true
}

func (b *Bot) requireActiveGuildSession(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
	cmdName string,
) (guildSession, bool) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return guildSession{}, false
	}

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok {
		b.replyEphemeral(e, "I'm not connected to a voice channel in this server. Run `/join` first.")
		return guildSession{}, false
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer interaction", slog.String("command", cmdName), slog.Any("err", err))
		return guildSession{}, false
	}
	return sess, true
}

func (b *Bot) handleQue(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "que")
	if !ok {
		return
	}

	song := e.SlashCommandInteractionData().String("song")
	playNext := e.SlashCommandInteractionData().Bool("play_next")
	ctx, cancel := context.WithTimeout(context.Background(), spotifyQueueTimeout)
	defer cancel()

	if sess.queue != nil {
		res, err := sess.queue.Enqueue(ctx, song, userID.String(), playNext)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not queue song: %s", formatUserPlaybackError(err)))
			return
		}
		b.updateDeferredText(e, formatQueueAddMessage(res))
		b.refreshStatusMenuAsync(guildID)
		b.scheduleDeleteInteractionResponse(e.Token(), b.queResponseDeleteDelay())
		return
	}

	if sess.audioOnly {
		b.updateDeferredText(e, errSpotifyAudioOnlyMsg)
		return
	}

	res, err := sess.spSession.Queue(ctx, song)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not queue song: %s", formatUserPlaybackError(err)))
		return
	}

	label := formatQueuedTrack(res)
	if res.StartedDirect {
		b.updateDeferredText(e, fmt.Sprintf("Started playing %s.", label))
		b.refreshStatusMenuAsync(guildID)
		b.scheduleDeleteInteractionResponse(e.Token(), b.queResponseDeleteDelay())
		return
	}
	b.updateDeferredText(e, fmt.Sprintf("Added %s to the queue.", label))
	b.refreshStatusMenuAsync(guildID)
	b.scheduleDeleteInteractionResponse(e.Token(), b.queResponseDeleteDelay())
}

func formatQueueAddMessage(res *QueueAddResult) string {
	if res == nil {
		return "Added to the queue."
	}
	label := formatQueueItemDisplay(&res.Item)
	srcLabel := media.Source(res.Item.Source).Label()

	if res.IsPlaylist && res.TrackCount > 1 {
		truncNote := ""
		if res.Truncated {
			truncNote = fmt.Sprintf(" (capped at %d tracks)", media.DefaultMaxPlaylistTracks)
		}
		if res.StartedNow {
			return fmt.Sprintf("Loaded **%d** tracks from %s playlist%s! Now playing %s, with **%d** more queued.",
				res.TrackCount, srcLabel, truncNote, label, res.TrackCount-1)
		}
		if res.PlayNext {
			return fmt.Sprintf("Queued **%d** tracks from %s playlist%s to **play next** (starting with %s at **#1**).",
				res.TrackCount, srcLabel, truncNote, label)
		}
		return fmt.Sprintf("Queued **%d** tracks from %s playlist%s starting at position **#%d** (first: %s).",
			res.TrackCount, srcLabel, truncNote, res.QueuePosition, label)
	}

	if res.StartedNow {
		return fmt.Sprintf("Now playing %s (%s).", label, srcLabel)
	}
	if res.PlayNext {
		return fmt.Sprintf("Queued %s (%s) to **play next** (**#1**).", label, srcLabel)
	}
	return fmt.Sprintf("Queued %s (%s) at position **#%d**. It will play after the current song finishes.", label, srcLabel, res.QueuePosition)
}

func formatQueueItemDisplay(item *state.QueueItem) string {
	if item == nil {
		return "track"
	}
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = item.URL
	}
	dur := ""
	if item.DurationMs > 0 {
		dur = fmt.Sprintf(" (`%s`)", formatDurationMs(item.DurationMs))
	}
	if artist := strings.TrimSpace(item.Artist); artist != "" {
		return fmt.Sprintf("**%s** — %s%s", title, artist, dur)
	}
	return fmt.Sprintf("**%s**%s", title, dur)
}

func (b *Bot) handleQueue(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if _, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "queue"); !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()

	embed, components, err := b.buildQueueMessage(ctx, guildID)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not load queue: %v", err))
		return
	}
	update := discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}
	if len(components) > 0 {
		update.Components = &components
	}
	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), update); err != nil {
		b.log.Warn("failed to update /queue response", slog.Any("err", err))
	}
}

func (b *Bot) handleHistory(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	histStore, ok := b.store.(PlayHistoryStore)
	if !ok || histStore == nil {
		b.replyEphemeral(e, "Play history storage is unavailable.")
		return
	}

	if err := e.DeferCreateMessage(true); err != nil {
		b.log.Warn("failed to defer /history interaction", slog.Any("err", err))
		return
	}

	data := e.SlashCommandInteractionData()
	query := strings.TrimSpace(data.String("query"))
	limit := data.Int("limit")
	if limit <= 0 {
		limit = 10
	} else if limit > 25 {
		limit = 25
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	items, err := histStore.ListPlayHistory(ctx, guildID.String(), query, limit)
	cancel()
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not load play history: %v", err))
		return
	}
	if len(items) == 0 {
		if query != "" {
			b.updateDeferredText(e, fmt.Sprintf("No recently played songs matched **%s**.", query))
			return
		}
		b.updateDeferredText(e, "No songs have been recorded in this server's play history yet.")
		return
	}

	embed := buildHistoryEmbed(items, query)
	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}); err != nil {
		b.log.Warn("failed to update /history response", slog.Any("err", err))
	}
}

func buildHistoryEmbed(items []state.PlayHistoryItem, query string) discord.Embed {
	title := "Recently Played"
	if q := strings.TrimSpace(query); q != "" {
		title = fmt.Sprintf("Recently Played — %q", q)
	}

	var desc strings.Builder
	shown := 0
	for i, item := range items {
		name := strings.TrimSpace(item.Title)
		if name == "" {
			name = strings.TrimSpace(item.URL)
		}
		if name == "" {
			name = "Unknown track"
		}

		displayTitle := fmt.Sprintf("**%s**", name)
		linkURL := normalizeHistoryURL(item.Source, item.URL)
		if strings.HasPrefix(linkURL, "https://") || strings.HasPrefix(linkURL, "http://") {
			displayTitle = fmt.Sprintf("**[%s](%s)**", escapeMarkdownLinkText(name), linkURL)
		}

		var line strings.Builder
		fmt.Fprintf(&line, "%d. %s", i+1, displayTitle)
		if artist := strings.TrimSpace(item.Artist); artist != "" {
			fmt.Fprintf(&line, " — %s", artist)
		}
		if item.DurationMs > 0 {
			fmt.Fprintf(&line, " (`%s`)", formatDurationMs(item.DurationMs))
		}

		var meta []string
		if src := strings.TrimSpace(item.Source); src != "" {
			meta = append(meta, media.Source(src).Label())
		}
		if req := strings.TrimSpace(item.RequestedBy); req != "" {
			meta = append(meta, fmt.Sprintf("queued by <@%s>", req))
		}
		if !item.PlayedAt.IsZero() {
			meta = append(meta, fmt.Sprintf("<t:%d:R>", item.PlayedAt.Unix()))
		}
		if len(meta) > 0 {
			fmt.Fprintf(&line, "\n   %s", strings.Join(meta, " • "))
		}
		line.WriteString("\n")

		entry := line.String()
		if desc.Len()+len(entry) > 3950 {
			break
		}
		desc.WriteString(entry)
		shown++
	}

	footerText := fmt.Sprintf("Showing %d song(s) • Use /history query:<name> to search", shown)
	if shown < len(items) {
		footerText = fmt.Sprintf("Showing %d of %d song(s) • Use /history query:<name> to search", shown, len(items))
	}

	return discord.Embed{
		Title:       title,
		Description: strings.TrimSpace(desc.String()),
		Color:       spotifyGreenColor,
		Footer:      &discord.EmbedFooter{Text: footerText},
	}
}

func normalizeHistoryURL(source, rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ""
	}
	if strings.HasPrefix(u, "spotify:track:") {
		if id := strings.TrimPrefix(u, "spotify:track:"); id != "" {
			return "https://open.spotify.com/track/" + id
		}
	}
	if strings.HasPrefix(u, "spotify:episode:") {
		if id := strings.TrimPrefix(u, "spotify:episode:"); id != "" {
			return "https://open.spotify.com/episode/" + id
		}
	}
	return u
}

func escapeMarkdownLinkText(s string) string {
	r := strings.NewReplacer("[", `\[`, "]", `\]`)
	return r.Replace(s)
}

func (b *Bot) recordPlayHistory(guildID snowflake.ID, item state.PlayHistoryItem) {
	if b.store == nil {
		return
	}
	histStore, ok := b.store.(PlayHistoryStore)
	if !ok || histStore == nil {
		return
	}
	item.GuildID = guildID.String()
	item.URL = normalizeHistoryURL(item.Source, item.URL)
	if strings.TrimSpace(item.URL) == "" && strings.TrimSpace(item.Title) == "" {
		return
	}
	if item.PlayedAt.IsZero() {
		item.PlayedAt = time.Now().UTC()
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	defer cancel()
	if _, err := histStore.RecordPlayHistory(ctx, item); err != nil {
		b.log.Warn("failed recording play history", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	}
}

func (b *Bot) recordSpotifyPlayHistory(guildID snowflake.ID, st *spotify.Status) {
	if st == nil || st.Stopped || st.Paused || st.Track == nil {
		return
	}
	title := strings.TrimSpace(st.Track.Name)
	uri := strings.TrimSpace(st.Track.URI)
	if title == "" {
		return
	}
	b.recordPlayHistory(guildID, state.PlayHistoryItem{
		Source:     string(media.SourceSpotify),
		URL:        uri,
		Title:      title,
		Artist:     strings.Join(st.Track.Artists, ", "),
		DurationMs: int64(st.Track.DurationMs),
		PlayedAt:   time.Now().UTC(),
	})
}

func (b *Bot) handleRemove(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "remove")
	if !ok {
		return
	}
	if sess.queue == nil {
		b.updateDeferredText(e, "Queue tracking is unavailable on this session.")
		return
	}

	pos := e.SlashCommandInteractionData().Int("position")
	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	defer cancel()

	removed, err := sess.queue.RemoveAt(ctx, pos)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not remove item #%d: %v", pos, err))
		return
	}
	if removed == nil {
		b.updateDeferredText(e, fmt.Sprintf("No song at queue position **#%d**. Run `/queue` to see valid positions.", pos))
		return
	}
	b.updateDeferredText(e, fmt.Sprintf("Removed **#%d**: %s (%s).", pos, formatQueueItemDisplay(removed), media.Source(removed.Source).Label()))
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handleMove(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "move")
	if !ok {
		return
	}
	if sess.queue == nil {
		b.updateDeferredText(e, "Queue tracking is unavailable on this session.")
		return
	}

	fromPos := e.SlashCommandInteractionData().Int("from")
	toPos := e.SlashCommandInteractionData().Int("to")
	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	defer cancel()

	moved, err := sess.queue.Move(ctx, fromPos, toPos)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not move item: %v", err))
		return
	}
	if moved == nil {
		b.updateDeferredText(e, fmt.Sprintf("Invalid queue position (**#%d** → **#%d**). Run `/queue` to see valid positions.", fromPos, toPos))
		return
	}
	if fromPos == toPos {
		b.updateDeferredText(e, fmt.Sprintf("%s is already at position **#%d**.", formatQueueItemDisplay(moved), toPos))
		return
	}
	b.updateDeferredText(e, fmt.Sprintf("Moved %s from **#%d** to **#%d**.", formatQueueItemDisplay(moved), fromPos, toPos))
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handleShuffle(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "shuffle")
	if !ok {
		return
	}
	if sess.queue == nil {
		b.updateDeferredText(e, "Queue tracking is unavailable on this session.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	defer cancel()

	count, err := sess.queue.Shuffle(ctx)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not shuffle queue: %v", err))
		return
	}
	switch count {
	case 0:
		b.updateDeferredText(e, "The queue is empty — nothing to shuffle.")
	case 1:
		b.updateDeferredText(e, "Only **1** song is in the queue — add more songs to shuffle.")
	default:
		b.updateDeferredText(e, fmt.Sprintf("Shuffled **%d** upcoming songs in the queue.", count))
		b.refreshStatusMenuAsync(guildID)
	}
}

func (b *Bot) handleClear(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "clear")
	if !ok {
		return
	}
	if sess.queue == nil {
		b.updateDeferredText(e, "Queue tracking is unavailable on this session.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	defer cancel()

	cleared, err := sess.queue.Clear(ctx)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not clear queue: %v", err))
		return
	}
	if cleared == 0 {
		b.updateDeferredText(e, "The queue is already empty.")
		return
	}
	b.updateDeferredText(e, fmt.Sprintf("Cleared **%d** song(s) from the queue.", cleared))
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handlePause(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "pause")
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()

	if sess.queue != nil {
		msg, err := sess.queue.Pause(ctx)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not pause playback: %s", formatUserPlaybackError(err)))
			return
		}
		b.updateDeferredText(e, msg)
		b.refreshStatusMenuAsync(guildID)
		return
	}
	if err := sess.spSession.Pause(ctx); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not pause playback: %s", formatUserPlaybackError(err)))
		return
	}
	b.updateDeferredText(e, "Paused playback.")
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handleResume(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "resume")
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyResumeTimeout)
	defer cancel()

	if sess.queue != nil {
		msg, err := sess.queue.Resume(ctx)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not resume playback: %s", formatUserPlaybackError(err)))
			return
		}
		b.updateDeferredText(e, msg)
		b.refreshStatusMenuAsync(guildID)
		return
	}
	if err := sess.spSession.Resume(ctx); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not resume playback: %s", formatUserPlaybackError(err)))
		return
	}
	b.updateDeferredText(e, "Resumed playback.")
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handleSeek(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok {
		b.replyEphemeral(e, "I'm not connected to a voice channel in this server. Run `/join` first.")
		return
	}

	rawPos := e.SlashCommandInteractionData().String("position")
	posMs, parseErr := parseSeekPosition(rawPos)
	if parseErr != nil {
		b.replyEphemeral(e, parseErr.Error())
		return
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /seek interaction", slog.Any("err", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyResumeTimeout)
	defer cancel()

	if sess.queue != nil {
		msg, err := sess.queue.Seek(ctx, posMs)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not seek: %s", formatUserPlaybackError(err)))
			return
		}
		b.updateDeferredText(e, msg)
		b.refreshStatusMenuAsync(guildID)
		return
	}

	if seeker, ok := sess.spSession.(spotifySeekSession); ok && seeker != nil {
		if err := seeker.Seek(ctx, posMs); err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not seek: %s", formatUserPlaybackError(err)))
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("Seeked to `%s`.", formatDurationMs(posMs)))
		b.refreshStatusMenuAsync(guildID)
		return
	}
	b.updateDeferredText(e, "Seeking is unavailable on this session.")
}

func formatQueuedTrack(res *spotify.QueueResult) string {
	if res == nil {
		return "track"
	}
	if res.Title != "" {
		if len(res.Artists) > 0 {
			return fmt.Sprintf("**%s** — %s", res.Title, strings.Join(res.Artists, ", "))
		}
		return fmt.Sprintf("**%s**", res.Title)
	}
	return fmt.Sprintf("`%s`", res.URI)
}

func (b *Bot) handleNext(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "next")
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyResumeTimeout)
	defer cancel()
	if sess.queue != nil {
		msg, err := sess.queue.Skip(ctx)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not skip to the next song: %s", formatUserPlaybackError(err)))
			return
		}
		b.updateDeferredText(e, msg)
		b.refreshStatusMenuAsync(guildID)
		return
	}
	if err := sess.spSession.Next(ctx); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not skip to the next song: %s", formatUserPlaybackError(err)))
		return
	}
	b.updateDeferredText(e, "Skipped to the next song.")
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handlePrevious(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "previous")
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	if sess.queue != nil {
		msg, err := sess.queue.Previous(ctx)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not go back to the previous song: %s", formatUserPlaybackError(err)))
			return
		}
		b.updateDeferredText(e, msg)
		b.refreshStatusMenuAsync(guildID)
		return
	}
	if err := sess.spSession.Previous(ctx); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not go back to the previous song: %s", formatUserPlaybackError(err)))
		return
	}
	b.updateDeferredText(e, "Went back to the previous song.")
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handleVolume(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "volume")
	if !ok {
		return
	}

	percent := e.SlashCommandInteractionData().Int("percent")
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}

	if sess.queue != nil {
		sess.queue.SetVolume(percent)
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	if err := sess.spSession.SetVolume(ctx, percent); err != nil {
		if sess.queue != nil && sess.queue.IsPlayingExternal() {
			b.updateDeferredText(e, fmt.Sprintf("Playback volume set to **%d%%**.", percent))
			b.refreshStatusMenuAsync(guildID)
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("Could not update volume: %s", formatUserPlaybackError(err)))
		return
	}
	b.persistSessionSnapshot(guildID, sess.spSession, percent)
	b.updateDeferredText(e, fmt.Sprintf("Volume set to **%d%%**.", percent))
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handleStatus(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
) {
	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /status interaction", slog.Any("err", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()

	embed, components, err := b.buildStatusMessage(ctx, guildID, userID)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Failed to query playback status: %s", formatUserPlaybackError(err)))
		return
	}

	update := discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}
	if len(components) > 0 {
		update.Components = &components
	}
	msg, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), update)
	if err != nil {
		b.log.Warn("failed to update /status response", slog.Any("err", err))
		return
	}
	if msg != nil {
		b.setStatusMenu(guildID, msg.ChannelID, msg.ID, userID)
	}
}

func (b *Bot) handleQuality(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok {
		b.replyEphemeral(e, "I'm not connected to a voice channel in this server. Run `/join` first.")
		return
	}

	qc, ok := sess.spSession.(audioQualityController)
	if !ok || qc == nil {
		b.replyEphemeral(e, "Live audio quality switching is unavailable on this session.")
		return
	}

	chBitrate := b.voiceChannelBitrate(sess.channelID)
	rawLevel := strings.TrimSpace(e.SlashCommandInteractionData().String("level"))
	if rawLevel == "" {
		capInfo := "Sessions start at the highest lossless Opus bitrate allowed by the voice channel"
		if chBitrate > 0 {
			capInfo = fmt.Sprintf("Discord voice channel <#%s> cap: **%d kbps** (sessions automatically match the channel's maximum bitrate to prevent Discord SFU packet drops)", sess.channelID, chBitrate/1000)
		}
		b.replyPublic(
			e,
			fmt.Sprintf(
				"Current Discord audio quality: **%s**.\n%s. Use `/quality level:<preset>` to adjust live.",
				audio.QualityLabel(qc.AudioBitrate()),
				capInfo,
			),
		)
		return
	}

	preset, valid := audio.ParseQualityPreset(rawLevel)
	if !valid {
		b.replyEphemeral(e, fmt.Sprintf("Unknown quality preset %q.", rawLevel))
		return
	}
	targetBitrate := clampBitrateToChannel(preset.Bitrate, chBitrate)
	if err := qc.SetAudioBitrate(targetBitrate); err != nil {
		b.replyEphemeral(e, fmt.Sprintf("Could not update audio quality: %v", err))
		return
	}
	if chBitrate > 0 && targetBitrate < preset.Bitrate {
		b.replyPublic(
			e,
			fmt.Sprintf(
				"Audio quality switched live to **%s** (capped from %s to match <#%s>'s Discord channel limit of %d kbps so Discord does not drop packets).",
				audio.QualityLabel(targetBitrate),
				preset.Label,
				sess.channelID,
				chBitrate/1000,
			),
		)
		b.refreshStatusMenuAsync(guildID)
		return
	}
	b.replyPublic(
		e,
		fmt.Sprintf("Audio quality switched live to **%s**.", audio.QualityLabel(targetBitrate)),
	)
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) handleBenchmarks(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	benchStore, ok := b.store.(BenchmarkStore)
	if !ok || benchStore == nil {
		b.replyEphemeral(e, "Song benchmark storage is unavailable.")
		return
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /benchmarks interaction", slog.Any("err", err))
		return
	}

	count := e.SlashCommandInteractionData().Int("count")
	if count <= 0 {
		count = 5
	} else if count > 10 {
		count = 10
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	rows, err := benchStore.ListSongBenchmarks(ctx, guildID.String(), count)
	cancel()
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Failed loading benchmarks: %v", err))
		return
	}
	if len(rows) == 0 {
		b.updateDeferredText(e, "No completed or skipped track benchmarks recorded for this server yet.")
		return
	}

	var desc strings.Builder
	for i, r := range rows {
		title := r.TrackName
		if title == "" {
			title = r.TrackURI
		}
		if r.Artists != "" {
			title = fmt.Sprintf("**%s** — %s", title, r.Artists)
		} else {
			title = fmt.Sprintf("**%s**", title)
		}

		badge := "OK"
		if r.Anomaly != "" {
			badge = "WARN: " + r.Anomaly
		}

		entry := fmt.Sprintf(
			"%d. %s [%s]\n`Wall %s / Media %s (Exp %s)` • Drift `%+dms` (`%.3fx`) • End `%s`\n`Frames %d/%d` • Underruns `%d` • Drops `%d` • Gap `R:%dms S:%d-%dms` • Q `%d-%d` • CPU `%.1f%%/%.1f%%` (<t:%d:R>)\n\n",
			i+1,
			title,
			badge,
			formatDurationMs(r.ActualWallMs),
			formatDurationMs(r.PlayedSpotifyMs),
			formatDurationMs(r.ExpectedDurationMs),
			r.DriftMs,
			r.SpeedRatio,
			r.EndReason,
			r.FramesSent,
			r.FramesEncoded,
			r.Underruns,
			r.FramesDropped,
			r.MaxReadGapMs,
			r.MinSendGapMs,
			r.MaxSendGapMs,
			r.MinQueueDepth,
			r.MaxQueueDepth,
			r.AvgCPUPct,
			r.PeakCPUPct,
			r.EndedAt.Unix(),
		)
		if desc.Len()+len(entry) > 3950 {
			break
		}
		desc.WriteString(entry)
	}

	embed := discord.Embed{
		Title:       "Recent Playback Benchmarks",
		Description: strings.TrimSpace(desc.String()),
		Color:       spotifyGreenColor,
	}
	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}); err != nil {
		b.log.Warn("failed to update /benchmarks response", slog.Any("err", err))
	}
}

func (b *Bot) buildInviteMessage(appID snowflake.ID, public bool) (discord.MessageCreate, error) {
	if appID == 0 && b != nil && b.client != nil {
		appID = b.client.ApplicationID
	}
	if appID == 0 {
		return discord.MessageCreate{}, fmt.Errorf("invite link is unavailable right now")
	}

	inviteURL := InviteURL(appID)
	desc := fmt.Sprintf(
		"Click **Add Bot to Server** below or open the [Discord OAuth2 Invite Link](%s) to add this bot to another server.\n\n**Permissions requested:** `View Channels`, `Connect`, `Speak`",
		inviteURL,
	)
	if b != nil && b.cfg != nil && len(b.cfg.GuildIDs) > 0 {
		desc += "\n\n**Note:** `GUILD_IDS` is currently set on this instance, so add the new server ID to `GUILD_IDS` (or clear `GUILD_IDS`) for commands to work there."
	}

	msg := discord.MessageCreate{
		Embeds: []discord.Embed{
			{
				Title:       "Invite Music Bot to Your Server",
				Description: desc,
				Color:       spotifyGreenColor,
			},
		},
		Components: []discord.LayoutComponent{
			discord.NewActionRow(
				discord.NewLinkButton("Add Bot to Server", inviteURL),
			),
		},
	}
	if !public {
		msg.Flags = discord.MessageFlagEphemeral
	}
	return msg, nil
}

func (b *Bot) handleInvite(
	e *events.ApplicationCommandInteractionCreate,
	userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	var appID snowflake.ID
	if b.client != nil {
		appID = b.client.ApplicationID
	}
	if appID == 0 {
		appID = e.ApplicationID()
	}

	public := e.SlashCommandInteractionData().Bool("public")
	msg, err := b.buildInviteMessage(appID, public)
	if err != nil {
		b.replyEphemeral(e, "Invite link is unavailable right now (bot application ID is not initialized).")
		return
	}
	if err := e.CreateMessage(msg); err != nil {
		b.log.Warn("failed to send /invite reply", slog.Any("err", err))
	}
}

func (b *Bot) onVoiceStateUpdate(e *events.GuildVoiceStateUpdate) {
	if b.shuttingDown.Load() {
		return
	}
	guildID := e.VoiceState.GuildID
	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok {
		return
	}

	selfID := b.selfBotID()

	channelID := sess.channelID
	if e.VoiceState.UserID == selfID {
		if e.VoiceState.ChannelID == nil {
			b.cancelEmptyLeave(guildID)
			if popped, exists := b.sessions.PopByGuild(guildID); exists {
				go func() {
					b.opMu.Lock()
					b.saveLastPlaybackBeforeLeave(popped)
					ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
					b.clearSessionQueue(ctx, guildID, popped.queue)
					b.deleteSavedSession(guildID)
					b.teardownSession(ctx, popped, "bot disconnected from voice")
					cancel()
					b.opMu.Unlock()
					b.refreshStatusMenuAsync(guildID)
				}()
			} else {
				b.deleteSavedSession(guildID)
			}
			return
		}
		channelID = *e.VoiceState.ChannelID
		b.sessions.UpdateChannel(guildID, channelID)
		b.updateSavedChannel(guildID, channelID)
		b.syncSessionChannelBitrate(channelID, sess.spSession)
	}

	if b.humanListeners(guildID, channelID, selfID) > 0 {
		if b.cancelEmptyLeave(guildID) {
			b.log.Info("listener rejoined; cancelled auto-leave", slog.String("guild_id", guildID.String()), slog.String("channel_id", channelID.String()))
		}
		return
	}

	b.scheduleEmptyLeave(guildID, channelID)
}

func (b *Bot) humanListeners(guildID, channelID, selfID snowflake.ID) int {
	if b.listenerCounter != nil {
		return b.listenerCounter(guildID, channelID, selfID)
	}
	return b.countHumanListeners(guildID, channelID, selfID)
}

func (b *Bot) scheduleEmptyLeave(guildID, channelID snowflake.ID) {
	b.leaveTimerMu.Lock()
	defer b.leaveTimerMu.Unlock()

	if b.leaveTimers == nil {
		b.leaveTimers = make(map[snowflake.ID]*time.Timer)
	}
	if b.leaveTimerGen == nil {
		b.leaveTimerGen = make(map[snowflake.ID]uint64)
	}
	if _, exists := b.leaveTimers[guildID]; exists {
		return
	}

	b.leaveTimerGen[guildID]++
	gen := b.leaveTimerGen[guildID]

	delay := b.emptyLeaveDelay
	if delay <= 0 {
		delay = emptyLeaveGracePeriod
	}

	b.leaveTimers[guildID] = time.AfterFunc(delay, func() {
		b.onEmptyLeaveTimer(guildID, gen)
	})
	b.log.Info(
		"voice channel empty; waiting before leaving",
		slog.String("guild_id", guildID.String()),
		slog.String("channel_id", channelID.String()),
		slog.Duration("grace", delay),
	)
}

func (b *Bot) cancelEmptyLeave(guildID snowflake.ID) bool {
	b.leaveTimerMu.Lock()
	defer b.leaveTimerMu.Unlock()

	if b.leaveTimerGen == nil {
		b.leaveTimerGen = make(map[snowflake.ID]uint64)
	}
	b.leaveTimerGen[guildID]++

	timer, exists := b.leaveTimers[guildID]
	if !exists {
		return false
	}
	timer.Stop()
	delete(b.leaveTimers, guildID)
	return true
}

func (b *Bot) cancelAllEmptyLeaves() {
	b.leaveTimerMu.Lock()
	defer b.leaveTimerMu.Unlock()

	for guildID, timer := range b.leaveTimers {
		timer.Stop()
		delete(b.leaveTimers, guildID)
		if b.leaveTimerGen != nil {
			b.leaveTimerGen[guildID]++
		}
	}
}

func (b *Bot) onEmptyLeaveTimer(guildID snowflake.ID, gen uint64) {
	b.leaveTimerMu.Lock()
	if b.leaveTimerGen[guildID] != gen {
		b.leaveTimerMu.Unlock()
		return
	}
	delete(b.leaveTimers, guildID)
	b.leaveTimerMu.Unlock()

	if b.shuttingDown.Load() {
		return
	}

	b.opMu.Lock()
	defer b.opMu.Unlock()

	if b.shuttingDown.Load() {
		return
	}

	b.leaveTimerMu.Lock()
	stale := b.leaveTimerGen[guildID] != gen
	b.leaveTimerMu.Unlock()
	if stale {
		return
	}

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok {
		return
	}
	if b.humanListeners(guildID, sess.channelID, b.selfBotID()) > 0 {
		b.log.Debug("skipping auto-leave; listeners present", slog.String("guild_id", guildID.String()))
		return
	}

	popped, ok := b.sessions.PopByGuild(guildID)
	if !ok {
		return
	}

	b.saveLastPlaybackBeforeLeave(popped)
	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	b.clearSessionQueue(ctx, guildID, popped.queue)
	b.deleteSavedSession(guildID)
	b.teardownSession(ctx, popped, "voice channel empty after grace period")
	cancel()
	b.refreshStatusMenuAsync(guildID)
}

func (b *Bot) effectiveIdleLeaveTimeout() time.Duration {
	if b.idleLeaveConfigured {
		if b.idleLeaveTimeout <= 0 {
			return 0
		}
		return b.idleLeaveTimeout
	}
	if b.idleLeaveTimeout > 0 {
		return b.idleLeaveTimeout
	}
	if b.idleLeaveTimeout < 0 {
		return 0
	}
	if b.cfg != nil && b.cfg.IdleLeaveTimeout > 0 {
		return b.cfg.IdleLeaveTimeout
	}
	return defaultIdleLeaveTimeout
}

func (b *Bot) effectiveIdleCheckInterval(timeout time.Duration) time.Duration {
	if b.idleCheckInterval > 0 {
		return b.idleCheckInterval
	}
	interval := defaultIdleCheckInterval
	if timeout > 0 && timeout < interval {
		interval = max(timeout/4, 100*time.Millisecond)
	}
	return interval
}

func (b *Bot) registerSession(sess guildSession) {
	if sess.queue != nil && sess.ownerUserID != 0 {
		sess.queue.SetHostUserID(sess.ownerUserID.String())
	}
	timeout := b.effectiveIdleLeaveTimeout()
	var (
		mon      *idleMonitor
		monCtx   context.Context
		interval time.Duration
	)
	if timeout > 0 {
		var cancel context.CancelFunc
		monCtx, cancel = context.WithCancel(context.Background())
		mon = &idleMonitor{
			cancel: cancel,
			done:   make(chan struct{}),
		}
		sess.idle = mon
		interval = b.effectiveIdleCheckInterval(timeout)
	}
	b.sessions.Set(sess)
	if mon != nil {
		go b.runIdleMonitor(monCtx, sess.guildID, mon, timeout, interval)
	}
}

func isSessionActivelyPlaying(ctx context.Context, sess guildSession) bool {
	if sess.queue != nil {
		if ext := sess.queue.ExternalStatus(); ext != nil {
			return !ext.Paused
		}
	}
	if !sess.audioOnly && sess.spSession != nil {
		pollCtx, cancel := context.WithTimeout(ctx, spotifyCallTimeout)
		st, err := sess.spSession.Status(pollCtx)
		cancel()
		if err == nil && st != nil && !st.Stopped && !st.Paused && st.Track != nil && st.Track.URI != "" {
			return true
		}
	}
	return false
}

func (b *Bot) runIdleMonitor(
	ctx context.Context,
	guildID snowflake.ID,
	mon *idleMonitor,
	timeout, interval time.Duration,
) {
	defer close(mon.done)

	lastActiveAt := time.Now()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if b.shuttingDown.Load() {
				return
			}
			sess, ok := b.sessions.GetByGuild(guildID)
			if !ok || sess.idle != mon {
				return
			}
			if isSessionActivelyPlaying(ctx, sess) {
				lastActiveAt = time.Now()
				continue
			}
			if time.Since(lastActiveAt) < timeout {
				continue
			}

			if b.tryDisconnectIdleSession(ctx, guildID, mon, timeout) {
				return
			}
			lastActiveAt = time.Now()
		}
	}
}

func (b *Bot) tryDisconnectIdleSession(ctx context.Context, guildID snowflake.ID, mon *idleMonitor, timeout time.Duration) bool {
	if ctx.Err() != nil || b.shuttingDown.Load() {
		return true
	}

	b.opMu.Lock()
	defer b.opMu.Unlock()

	if ctx.Err() != nil || b.shuttingDown.Load() {
		return true
	}

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle != mon {
		return true
	}

	if isSessionActivelyPlaying(ctx, sess) {
		return false
	}

	if b.log != nil {
		b.log.Info(
			"idle playback timeout reached; disconnecting",
			slog.String("guild_id", guildID.String()),
			slog.Duration("timeout", timeout),
		)
	}

	b.cancelEmptyLeave(guildID)
	popped, ok := b.sessions.PopByGuild(guildID)
	if !ok {
		return true
	}

	b.saveLastPlaybackBeforeLeave(popped)
	teardownCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	b.clearSessionQueue(teardownCtx, guildID, popped.queue)
	b.deleteSavedSession(guildID)
	b.teardownSession(teardownCtx, popped, "no music playing after idle timeout")
	cancel()
	b.refreshStatusMenuAsync(guildID)
	return true
}

func (b *Bot) onGuildReady(e *events.GuildReady) {
	if b.shuttingDown.Load() {
		return
	}
	go func() {
		_ = b.syncGuildCommands(e.GuildID, false)
	}()

	if b.store == nil {
		return
	}
	if !b.markRestoreAttempted(e.GuildID) {
		return
	}
	go b.tryRestoreGuild(e.GuildID)
}

func (b *Bot) onGuildJoin(e *events.GuildJoin) {
	if b.shuttingDown.Load() {
		return
	}
	go func() {
		_ = b.syncGuildCommands(e.GuildID, true)
	}()
}

func (b *Bot) markRestoreAttempted(guildID snowflake.ID) bool {
	b.restoreMu.Lock()
	defer b.restoreMu.Unlock()
	if b.restoredGuilds[guildID] {
		return false
	}
	b.restoredGuilds[guildID] = true
	return true
}

func (b *Bot) tryRestoreGuild(guildID snowflake.ID) {
	if b.store == nil || b.shuttingDown.Load() || b.restoreCtx.Err() != nil {
		return
	}

	dbCtx, dbCancel := context.WithTimeout(b.restoreCtx, stateDBTimeout)
	saved, err := b.store.GetSession(dbCtx, guildID.String())
	dbCancel()
	if err != nil {
		b.log.Warn("failed loading saved guild session", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return
	}
	if saved == nil {
		return
	}

	if !b.access.IsGuildAllowed(guildID) {
		b.deleteSavedSession(guildID)
		return
	}
	if time.Since(saved.UpdatedAt) > maxRestoreAge {
		b.log.Info("discarding stale saved session", slog.String("guild_id", guildID.String()), slog.Time("updated_at", saved.UpdatedAt))
		b.deleteSavedSession(guildID)
		return
	}

	channelID, chErr := snowflake.Parse(saved.ChannelID)
	ownerUserID, userErr := snowflake.Parse(saved.OwnerUserID)
	if chErr != nil || userErr != nil {
		b.log.Warn("discarding malformed saved session IDs", slog.String("guild_id", guildID.String()))
		b.deleteSavedSession(guildID)
		return
	}

	if b.humanListeners(guildID, channelID, b.selfBotID()) == 0 {
		b.log.Info("skipping restore: voice channel empty", slog.String("guild_id", guildID.String()), slog.String("channel_id", channelID.String()))
		b.deleteSavedSession(guildID)
		return
	}

	b.opMu.Lock()
	if b.shuttingDown.Load() || b.restoreCtx.Err() != nil {
		b.opMu.Unlock()
		return
	}
	if _, hasGuild := b.sessions.GetByGuild(guildID); hasGuild {
		b.opMu.Unlock()
		return
	}
	if !saved.AudioOnly {
		if _, hasUser := b.sessions.GetByUser(ownerUserID); hasUser {
			b.opMu.Unlock()
			return
		}
	}

	var spSess spotify.Session
	startCtx, startCancel := context.WithTimeout(b.restoreCtx, spotifyStartTimeout)
	if saved.AudioOnly {
		aoMgr, ok := b.spotify.(spotify.AudioOnlyManager)
		if !ok {
			startCancel()
			b.opMu.Unlock()
			b.deleteSavedSession(guildID)
			return
		}
		spSess, err = aoMgr.StartAudioOnlySession(startCtx, guildID.String())
	} else {
		ls, lsErr := b.spotify.LinkStatus(saved.OwnerUserID)
		if lsErr != nil || !ls.Linked {
			startCancel()
			b.opMu.Unlock()
			b.deleteSavedSession(guildID)
			return
		}
		spSess, err = b.spotify.StartSession(startCtx, saved.OwnerUserID, guildID.String())
	}
	startCancel()
	if err != nil {
		b.opMu.Unlock()
		if errors.Is(err, spotify.ErrNotLinked) || errors.Is(err, spotify.ErrAuthExpired) || errors.Is(err, spotify.ErrPremiumRequired) {
			b.deleteSavedSession(guildID)
		}
		b.log.Warn("failed restoring playback session on startup",
			slog.String("guild_id", guildID.String()),
			slog.Bool("audio_only", saved.AudioOnly),
			slog.Any("err", err),
		)
		return
	}

	connectCtx, connectCancel := context.WithTimeout(b.restoreCtx, voiceConnectTimeout)
	conn, err := b.openVoiceConnection(connectCtx, guildID, channelID)
	connectCancel()
	if err != nil {
		b.opMu.Unlock()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		_ = spSess.Close(closeCtx)
		closeCancel()
		b.log.Warn("failed rejoining Discord voice channel on startup", slog.String("guild_id", guildID.String()), slog.String("channel_id", channelID.String()), slog.Any("err", err))
		return
	}

	provider := spSess.NewFrameProvider()
	if conn != nil {
		conn.SetOpusFrameProvider(provider)
	}
	b.syncSessionChannelBitrate(channelID, spSess)

	tracker := b.newGuildBenchmarkTracker(guildID, spSess, provider)
	initVol := b.cfg.SpotifyInitialVolume
	if saved.Volume >= 0 && saved.Volume <= 100 {
		initVol = saved.Volume
	}
	queueCoord := b.newGuildQueueCoordinator(guildID, initVol, spSess, tracker)
	b.cancelEmptyLeave(guildID)
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   channelID,
		ownerUserID: ownerUserID,
		audioOnly:   saved.AudioOnly,
		conn:        conn,
		provider:    provider,
		spSession:   spSess,
		benchmark:   tracker,
		queue:       queueCoord,
	})
	hasExtRestore := saved.ExtURL != "" && (saved.ExtWasPlaying || saved.ExtPaused)
	shouldResumeSpotify := !saved.AudioOnly && !hasExtRestore && saved.WasPlaying && (saved.TrackURI != "" || saved.ContextURI != "")
	if !shouldResumeSpotify {
		b.attachSessionHooks(guildID, spSess, tracker, queueCoord)
	}
	b.opMu.Unlock()

	b.log.Info(
		"restored voice and playback session",
		slog.String("guild_id", guildID.String()),
		slog.String("channel_id", channelID.String()),
		slog.String("owner_user_id", saved.OwnerUserID),
		slog.Bool("audio_only", saved.AudioOnly),
		slog.Bool("was_playing", saved.WasPlaying),
		slog.Bool("ext_restore", hasExtRestore),
	)

	if saved.Volume >= 0 && saved.Volume <= 100 && saved.Volume != b.cfg.SpotifyInitialVolume {
		volCtx, volCancel := context.WithTimeout(b.restoreCtx, spotifyCallTimeout)
		if err := spSess.SetVolume(volCtx, saved.Volume); err != nil {
			b.log.Warn("failed restoring playback volume", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
		volCancel()
	}

	if hasExtRestore && queueCoord != nil {
		extCtx, extCancel := context.WithTimeout(b.restoreCtx, spotifyResumeTimeout)
		if err := queueCoord.RestoreExternalPlayback(extCtx, *saved); err != nil {
			b.log.Warn("failed restoring external playback after restart",
				slog.String("guild_id", guildID.String()),
				slog.String("ext_url", saved.ExtURL),
				slog.Any("err", err),
			)
		}
		extCancel()
		return
	}

	if shouldResumeSpotify {
		resumeCtx, resumeCancel := context.WithTimeout(b.restoreCtx, spotifyResumeTimeout)
		if err := spSess.ResumePlayback(resumeCtx, saved.ContextURI, saved.TrackURI, saved.PositionMs); err != nil {
			b.log.Warn("failed resuming Spotify playback after restart", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		} else {
			b.log.Info(
				"resumed Spotify playback after restart",
				slog.String("guild_id", guildID.String()),
				slog.String("track_uri", saved.TrackURI),
				slog.Int64("position_ms", saved.PositionMs),
			)
		}
		resumeCancel()

		if _, stillActive := b.sessions.GetByGuild(guildID); stillActive && !b.shuttingDown.Load() {
			b.attachSessionHooks(guildID, spSess, tracker, queueCoord)
			stCtx, stCancel := context.WithTimeout(b.restoreCtx, spotifyCallTimeout)
			st, stErr := spSess.Status(stCtx)
			stCancel()
			if stErr == nil && st != nil {
				if queueCoord != nil {
					queueCoord.OnSpotifyState(st)
				}
				if tracker != nil {
					tracker.OnState(st)
				}
				if b.store != nil {
					vol, ctxURI, trkURI, posMs, wasPlaying := extractPlaybackFields(st, b.cfg.SpotifyInitialVolume)
					if trkURI != "" || ctxURI != "" {
						dbCtx, dbCancel := context.WithTimeout(context.Background(), stateDBTimeout)
						_ = b.store.UpdatePlayback(dbCtx, guildID.String(), vol, ctxURI, trkURI, posMs, wasPlaying)
						dbCancel()
					}
				}
			}
		}
	}
}

func (b *Bot) selfBotID() snowflake.ID {
	if b.client == nil {
		return 0
	}
	if id := b.client.ID(); id != 0 {
		return id
	}
	return b.client.ApplicationID
}

func (b *Bot) createAudioSender(logger *slog.Logger, provider voice.OpusFrameProvider, conn voice.Conn) voice.AudioSender {
	sender := newMonotonicAudioSenderWithOutput(logger, provider, disgoVoiceOutput{conn: conn}, opusFrameInterval)
	if provider != nil {
		b.sendersMu.Lock()
		if b.senders == nil {
			b.senders = make(map[voice.OpusFrameProvider]*monotonicAudioSender)
		}
		b.senders[provider] = sender
		b.sendersMu.Unlock()
	}
	return sender
}

func (b *Bot) senderForProvider(provider voice.OpusFrameProvider) senderStatsSource {
	if provider == nil {
		return nil
	}
	b.sendersMu.Lock()
	s := b.senders[provider]
	b.sendersMu.Unlock()
	if s == nil {
		return nil
	}
	return s
}

func (b *Bot) newGuildBenchmarkTracker(guildID snowflake.ID, spSess spotify.Session, provider voice.OpusFrameProvider) *songBenchmarkTracker {
	var benchStore BenchmarkStore
	if b.store != nil {
		if bs, ok := b.store.(BenchmarkStore); ok {
			benchStore = bs
		}
	}
	var audioSrc audioStatsSource
	if spSess != nil {
		if src, ok := spSess.(audioStatsSource); ok {
			audioSrc = src
		}
	}
	return newSongBenchmarkTracker(
		guildID.String(),
		b.log,
		benchStore,
		audioSrc,
		func() senderStatsSource {
			return b.senderForProvider(provider)
		},
	)
}

func (b *Bot) newGuildQueueCoordinator(guildID snowflake.ID, initialVolume int, spSess spotify.Session, tracker *songBenchmarkTracker) *queueCoordinator {
	var qs QueueStore
	if b.store != nil {
		if qStore, ok := b.store.(QueueStore); ok {
			qs = qStore
		}
	}
	qc := newQueueCoordinator(guildID.String(), initialVolume, qs, spSess, b.resolver, b.extPlayer, b.log)
	if tracker != nil {
		qc.SetBenchmarkTracker(tracker)
	}
	qc.SetOnTrackPlay(func(item state.QueueItem) {
		b.recordPlayHistory(guildID, state.PlayHistoryItem{
			Source:      item.Source,
			URL:         item.URL,
			Title:       item.Title,
			Artist:      item.Artist,
			DurationMs:  item.DurationMs,
			RequestedBy: item.RequestedBy,
			PlayedAt:    time.Now().UTC(),
		})
	})
	qc.SetOnChange(func() {
		b.refreshStatusMenuAsync(guildID)
	})
	return qc
}

func (b *Bot) attachStatePersistence(guildID snowflake.ID, spSess spotify.Session) {
	b.attachSessionHooks(guildID, spSess, nil, nil)
}

func (b *Bot) attachSessionHooks(guildID snowflake.ID, spSess spotify.Session, tracker *songBenchmarkTracker, queueCoord *queueCoordinator) {
	if spSess == nil {
		return
	}
	if pts, ok := spSess.(positionTickSource); ok {
		pts.OnPositionTick(func(tick spotify.PositionTick) {
			if b.shuttingDown.Load() {
				return
			}
			if queueCoord != nil {
				queueCoord.OnSpotifyPositionTick(tick)
			}
			if !tick.Paused && !tick.Loading && tick.PositionMs > 0 && (queueCoord == nil || !queueCoord.IsManagingQueue()) {
				if ps, ok := b.store.(positionStore); ok && ps != nil {
					if _, active := b.sessions.GetByGuild(guildID); active {
						ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
						err := ps.UpdatePosition(ctx, guildID.String(), tick.PositionMs)
						cancel()
						if err != nil {
							b.log.Warn("failed updating persisted playback position", slog.String("guild_id", guildID.String()), slog.Any("err", err))
						}
					}
				}
			}
			if tracker != nil && (queueCoord == nil || !queueCoord.IsPlayingExternal()) {
				tracker.OnPositionTick(tick)
			}
		})
	}
	spSess.OnStateChange(func(st *spotify.Status) {
		if b.shuttingDown.Load() || st == nil {
			return
		}
		if queueCoord != nil {
			queueCoord.OnSpotifyState(st)
		}
		if b.store != nil && (queueCoord == nil || !queueCoord.IsManagingQueue()) {
			if _, active := b.sessions.GetByGuild(guildID); active {
				vol, ctxURI, trkURI, posMs, wasPlaying := extractPlaybackFields(st, b.cfg.SpotifyInitialVolume)
				ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
				err := b.store.UpdatePlayback(ctx, guildID.String(), vol, ctxURI, trkURI, posMs, wasPlaying)
				cancel()
				if err != nil {
					b.log.Warn("failed updating persisted playback state", slog.String("guild_id", guildID.String()), slog.Any("err", err))
				}
			}
		}
		if tracker != nil && (queueCoord == nil || !queueCoord.IsPlayingExternal()) {
			tracker.OnState(st)
		}
		if queueCoord == nil || !queueCoord.IsPlayingExternal() {
			b.recordSpotifyPlayHistory(guildID, st)
			if b.markSpotifyMenuStateChanged(guildID, st) {
				b.refreshStatusMenuAsync(guildID)
			}
		}
	})
}

func (b *Bot) markSpotifyMenuStateChanged(guildID snowflake.ID, st *spotify.Status) bool {
	if st == nil {
		return false
	}
	trackURI := ""
	if st.Track != nil {
		trackURI = st.Track.URI
	}
	key := fmt.Sprintf("%t|%t|%s", st.Stopped, st.Paused, trackURI)

	b.statusMenuMu.Lock()
	defer b.statusMenuMu.Unlock()
	if b.lastMenuSpotKey == nil {
		b.lastMenuSpotKey = make(map[snowflake.ID]string)
	}
	if b.lastMenuSpotKey[guildID] == key {
		return false
	}
	b.lastMenuSpotKey[guildID] = key
	return true
}

func (b *Bot) saveNewSession(guildID, channelID, userID snowflake.ID, volume int, audioOnly bool) {
	if b.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	err := b.store.UpsertSession(ctx, state.SavedSession{
		GuildID:     guildID.String(),
		ChannelID:   channelID.String(),
		OwnerUserID: userID.String(),
		Volume:      volume,
		AudioOnly:   audioOnly,
	})
	cancel()
	if err != nil {
		b.log.Warn("failed saving active session", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	}
}

func (b *Bot) updateSavedChannel(guildID, channelID snowflake.ID) {
	if b.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	err := b.store.UpdateChannel(ctx, guildID.String(), channelID.String())
	cancel()
	if err != nil {
		b.log.Warn("failed updating saved channel", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	}
}

func (b *Bot) persistSessionSnapshot(guildID snowflake.ID, spSess spotify.Session, volumeOverride int) {
	if b.store == nil || spSess == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	st, err := spSess.Status(ctx)
	cancel()
	if err != nil {
		return
	}
	vol, ctxURI, trkURI, posMs, wasPlaying := extractPlaybackFields(st, volumeOverride)
	if volumeOverride >= 0 && volumeOverride <= 100 {
		vol = volumeOverride
	}
	dbCtx, dbCancel := context.WithTimeout(context.Background(), stateDBTimeout)
	err = b.store.UpdatePlayback(dbCtx, guildID.String(), vol, ctxURI, trkURI, posMs, wasPlaying)
	dbCancel()
	if err != nil {
		b.log.Warn("failed persisting playback snapshot", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	}
}

func (b *Bot) saveSessionSnapshotForShutdown(sess guildSession) {
	if b.store == nil {
		return
	}
	var st *spotify.Status
	if sess.spSession != nil {
		stCtx, stCancel := context.WithTimeout(context.Background(), 2*time.Second)
		st, _ = sess.spSession.Status(stCtx)
		stCancel()
	}
	saved := buildSavedSession(sess, st, b.cfg.SpotifyInitialVolume)
	dbCtx, dbCancel := context.WithTimeout(context.Background(), stateDBTimeout)
	err := b.store.UpsertSession(dbCtx, saved)
	dbCancel()
	if err != nil {
		b.log.Warn("failed saving shutdown session snapshot", slog.String("guild_id", sess.guildID.String()), slog.Any("err", err))
	}
}

func (b *Bot) deleteSavedSession(guildID snowflake.ID) {
	if b.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	err := b.store.DeleteSession(ctx, guildID.String())
	cancel()
	if err != nil {
		b.log.Warn("failed deleting saved session", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	}
}

func (b *Bot) saveLastPlaybackBeforeLeave(sess guildSession) {
	lpStore, ok := b.store.(LastPlaybackStore)
	if !ok || lpStore == nil {
		return
	}
	var st *spotify.Status
	if sess.spSession != nil && !sess.audioOnly && !isAudioOnlySession(sess.spSession) {
		stCtx, stCancel := context.WithTimeout(context.Background(), 2*time.Second)
		st, _ = sess.spSession.Status(stCtx)
		stCancel()
	}
	defaultVol := 80
	if b.cfg != nil {
		defaultVol = b.cfg.SpotifyInitialVolume
	}
	rec := buildLastPlayback(sess, st, defaultVol)
	if !rec.HasTrack() {
		return
	}
	dbCtx, dbCancel := context.WithTimeout(context.Background(), stateDBTimeout)
	err := lpStore.SaveLastPlayback(dbCtx, rec)
	dbCancel()
	if err != nil && b.log != nil {
		b.log.Warn("failed saving last playback snapshot", slog.String("guild_id", sess.guildID.String()), slog.Any("err", err))
	}
}

func buildLastPlayback(sess guildSession, st *spotify.Status, defaultVolume int) state.LastPlayback {
	vol, ctxURI, trkURI, posMs, _ := extractPlaybackFields(st, defaultVolume)
	rec := state.LastPlayback{
		GuildID:     sess.guildID.String(),
		OwnerUserID: sess.ownerUserID.String(),
		Volume:      vol,
		AudioOnly:   sess.audioOnly || isAudioOnlySession(sess.spSession),
		ContextURI:  ctxURI,
		TrackURI:    trkURI,
		PositionMs:  posMs,
	}
	if st != nil && st.Track != nil {
		rec.TrackTitle = st.Track.Name
		rec.TrackArtist = strings.Join(st.Track.Artists, ", ")
	}
	if sess.queue != nil {
		if ext := sess.queue.ExternalStatus(); ext != nil {
			rec.Volume = ext.Volume
			rec.ContextURI = ""
			rec.TrackURI = ""
			rec.TrackTitle = ""
			rec.TrackArtist = ""
			rec.PositionMs = 0
			rec.ExtSource = ext.Item.Source
			rec.ExtURL = ext.Item.URL
			rec.ExtTitle = ext.Item.Title
			rec.ExtArtist = ext.Item.Artist
			rec.ExtDurationMs = ext.Item.DurationMs
			rec.ExtThumbnailURL = ext.Item.ThumbnailURL
			rec.ExtPositionMs = ext.PositionMs
		} else if !rec.HasTrack() {
			if lastItem, lastVol := sess.queue.LastHistoryItem(); lastItem != nil {
				rec.Volume = lastVol
				if media.Source(lastItem.Source) == media.SourceSpotify {
					rec.TrackURI = lastItem.URL
					rec.TrackTitle = lastItem.Title
					rec.TrackArtist = lastItem.Artist
					rec.PositionMs = 0
				} else {
					rec.ExtSource = lastItem.Source
					rec.ExtURL = lastItem.URL
					rec.ExtTitle = lastItem.Title
					rec.ExtArtist = lastItem.Artist
					rec.ExtDurationMs = lastItem.DurationMs
					rec.ExtThumbnailURL = lastItem.ThumbnailURL
					rec.ExtPositionMs = 0
				}
			}
		}
	}
	return rec
}

func (b *Bot) clearSessionQueue(ctx context.Context, guildID snowflake.ID, queue *queueCoordinator) {
	if queue != nil {
		queue.ClearExternalState(ctx)
		if queue.store != nil {
			if _, err := queue.Clear(ctx); err != nil && b.log != nil {
				b.log.Warn("failed clearing session queue", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			}
			return
		}
		queue.cancelPrewarm()
	}
	if qs, ok := b.store.(QueueStore); ok && qs != nil {
		dbCtx, cancel := context.WithTimeout(ctx, stateDBTimeout)
		if _, err := qs.ClearQueue(dbCtx, guildID.String()); err != nil && b.log != nil {
			b.log.Warn("failed clearing persisted queue", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
		cancel()
	}
}

func buildSavedSession(sess guildSession, st *spotify.Status, defaultVolume int) state.SavedSession {
	vol, ctxURI, trkURI, posMs, wasPlaying := extractPlaybackFields(st, defaultVolume)
	saved := state.SavedSession{
		GuildID:     sess.guildID.String(),
		ChannelID:   sess.channelID.String(),
		OwnerUserID: sess.ownerUserID.String(),
		Volume:      vol,
		ContextURI:  ctxURI,
		TrackURI:    trkURI,
		PositionMs:  posMs,
		WasPlaying:  wasPlaying,
		AudioOnly:   sess.audioOnly || isAudioOnlySession(sess.spSession),
	}
	if sess.queue != nil {
		if ext := sess.queue.ExternalStatus(); ext != nil {
			saved.Volume = ext.Volume
			saved.ExtSource = ext.Item.Source
			saved.ExtURL = ext.Item.URL
			saved.ExtTitle = ext.Item.Title
			saved.ExtArtist = ext.Item.Artist
			saved.ExtDurationMs = ext.Item.DurationMs
			saved.ExtThumbnailURL = ext.Item.ThumbnailURL
			saved.ExtPositionMs = ext.PositionMs
			saved.ExtWasPlaying = !ext.Paused
			saved.ExtPaused = ext.Paused
		}
	}
	return saved
}

func extractPlaybackFields(st *spotify.Status, fallbackVolume int) (vol int, contextURI, trackURI string, posMs int64, wasPlaying bool) {
	vol = fallbackVolume
	if st == nil {
		return vol, "", "", 0, false
	}
	vol = volumePercentFromStatus(st, fallbackVolume)
	contextURI = st.ContextURI
	if st.Track != nil {
		trackURI = st.Track.URI
		posMs = st.Track.PositionMs
	}
	wasPlaying = st.Connected && !st.Stopped && !st.Paused && (trackURI != "" || contextURI != "")
	return vol, contextURI, trackURI, posMs, wasPlaying
}

func volumePercentFromStatus(st *spotify.Status, fallback int) int {
	if st == nil {
		return fallback
	}
	var pct int
	if st.VolumeSteps > 0 {
		pct = int((st.Volume * 100) / st.VolumeSteps)
	} else {
		pct = int(st.Volume)
	}
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func (b *Bot) countHumanListeners(guildID, channelID, selfID snowflake.ID) int {
	humans := 0
	for vs := range b.client.Caches.VoiceStates(guildID) {
		if vs.ChannelID == nil || *vs.ChannelID != channelID || vs.UserID == selfID {
			continue
		}
		if member, ok := b.client.Caches.Member(guildID, vs.UserID); ok && member.User.Bot {
			continue
		}
		humans++
	}
	return humans
}

func (b *Bot) teardownWithLock(sess guildSession, reason string) {
	b.opMu.Lock()
	defer b.opMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	b.teardownSession(ctx, sess, reason)
}

func (b *Bot) teardownSession(ctx context.Context, sess guildSession, reason string) {
	if sess.idle != nil {
		sess.idle.Stop()
	}
	if sess.queue != nil {
		sess.queue.Close()
	}
	if sess.benchmark != nil {
		sess.benchmark.Close(reason)
	}
	if sess.provider != nil {
		b.sendersMu.Lock()
		delete(b.senders, sess.provider)
		b.sendersMu.Unlock()
		sess.provider.Close()
	}
	if sess.conn != nil {
		sess.conn.Close(ctx)
	}
	if sess.spSession != nil {
		if err := sess.spSession.Close(ctx); err != nil {
			b.log.Warn("failed to close spotify session", slog.String("guild_id", sess.guildID.String()), slog.String("reason", reason), slog.Any("err", err))
		} else {
			b.log.Info("closed voice and spotify session", slog.String("guild_id", sess.guildID.String()), slog.String("reason", reason))
		}
	}
}

func (b *Bot) replyEphemeral(e *events.ApplicationCommandInteractionCreate, msg string) {
	if err := e.CreateMessage(discord.MessageCreate{
		Content: msg,
		Flags:   discord.MessageFlagEphemeral,
	}); err != nil {
		b.log.Warn("failed to send ephemeral reply", slog.Any("err", err))
	}
}

func (b *Bot) replyPublic(e *events.ApplicationCommandInteractionCreate, msg string) {
	if err := e.CreateMessage(discord.MessageCreate{
		Content: msg,
	}); err != nil {
		b.log.Warn("failed to send reply", slog.Any("err", err))
	}
}

func (b *Bot) updateDeferredText(e *events.ApplicationCommandInteractionCreate, msg string) {
	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
		Content: &msg,
	}); err != nil {
		b.log.Warn("failed to update deferred reply", slog.Any("err", err))
	}
}

func (b *Bot) queResponseDeleteDelay() time.Duration {
	if b.queDeleteDelay > 0 {
		return b.queDeleteDelay
	}
	return defaultQueResponseDeleteDelay
}

func (b *Bot) scheduleDeleteInteractionResponse(token string, delay time.Duration) {
	if token == "" {
		return
	}
	if delay <= 0 {
		delay = defaultQueResponseDeleteDelay
	}
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		if b.restoreCtx != nil {
			select {
			case <-b.restoreCtx.Done():
				return
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
		if b.shuttingDown.Load() {
			return
		}
		if err := b.deleteInteractionResponse(token); err != nil {
			b.log.Warn("failed to auto-delete interaction response", slog.Any("err", err))
		}
	}()
}

func (b *Bot) deleteInteractionResponse(token string) error {
	if b.interactionDeleter != nil {
		return b.interactionDeleter(token)
	}
	if b.client == nil || b.client.Rest == nil {
		return nil
	}
	return b.client.Rest.DeleteInteractionResponse(b.client.ApplicationID, token)
}

func (b *Bot) updateDeferredWithStatusMenu(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	content string,
) {
	renderCtx, renderCancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	embed, components, err := b.buildStatusMessage(renderCtx, guildID, userID)
	renderCancel()
	if err != nil {
		b.updateDeferredText(e, content)
		return
	}
	update := discord.MessageUpdate{
		Content: &content,
		Embeds:  &[]discord.Embed{embed},
	}
	if len(components) > 0 {
		update.Components = &components
	}
	msg, editErr := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), update)
	if editErr != nil {
		b.log.Warn("failed to update deferred reply with status menu", slog.Any("err", editErr))
		return
	}
	if msg != nil {
		b.setStatusMenu(guildID, msg.ChannelID, msg.ID, userID)
	}
}

func formatDurationMs(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	totalSec := ms / 1000
	hours := totalSec / 3600
	mins := (totalSec % 3600) / 60
	secs := totalSec % 60
	if hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, mins, secs)
	}
	return fmt.Sprintf("%d:%02d", mins, secs)
}

func clampBitrateToChannel(bitrate, channelBitrate int) int {
	if bitrate < audio.MinOpusBitrate {
		bitrate = audio.MinOpusBitrate
	}
	if bitrate > audio.MaxOpusBitrate {
		bitrate = audio.MaxOpusBitrate
	}
	if channelBitrate > 0 {
		capBitrate := channelBitrate
		if capBitrate < audio.MinOpusBitrate {
			capBitrate = audio.MinOpusBitrate
		}
		if capBitrate > audio.MaxOpusBitrate {
			capBitrate = audio.MaxOpusBitrate
		}
		if bitrate > capBitrate {
			bitrate = capBitrate
		}
	}
	return bitrate
}

func (b *Bot) voiceChannelBitrate(channelID snowflake.ID) int {
	if b.client == nil || channelID == 0 {
		return 0
	}
	if b.client.Caches != nil {
		if ch, ok := b.client.Caches.Channel(channelID); ok && ch != nil {
			if ac, ok := ch.(discord.GuildAudioChannel); ok && ac.Bitrate() > 0 {
				return ac.Bitrate()
			}
		}
	}
	if b.client.Rest != nil {
		if ch, err := b.client.Rest.GetChannel(channelID); err == nil && ch != nil {
			if ac, ok := ch.(discord.GuildAudioChannel); ok && ac.Bitrate() > 0 {
				return ac.Bitrate()
			}
		}
	}
	return 0
}

func (b *Bot) syncSessionChannelBitrate(channelID snowflake.ID, spSess spotify.Session) {
	if spSess == nil {
		return
	}
	qc, ok := spSess.(audioQualityController)
	if !ok || qc == nil {
		return
	}
	chBitrate := b.voiceChannelBitrate(channelID)
	if chBitrate <= 0 {
		return
	}
	cur := qc.AudioBitrate()
	if cur <= 0 {
		cur = audio.DefaultOpusBitrate
	}
	target := clampBitrateToChannel(cur, chBitrate)
	if target != cur {
		if err := qc.SetAudioBitrate(target); err != nil {
			b.log.Warn("failed syncing Opus bitrate to voice channel limit",
				slog.String("channel_id", channelID.String()),
				slog.Int("channel_bitrate_bps", chBitrate),
				slog.Any("err", err),
			)
			return
		}
		b.log.Info("synced Opus bitrate to Discord voice channel limit",
			slog.String("channel_id", channelID.String()),
			slog.Int("channel_bitrate_bps", chBitrate),
			slog.Int("opus_bitrate_bps", target),
		)
	}
}

func (b *Bot) onGuildChannelUpdate(e *events.GuildChannelUpdate) {
	if b.shuttingDown.Load() || e == nil || e.Channel == nil {
		return
	}
	ac, ok := e.Channel.(discord.GuildAudioChannel)
	if !ok || ac.Bitrate() <= 0 {
		return
	}
	sess, exists := b.sessions.GetByGuild(e.GuildID)
	if !exists || sess.channelID != e.ChannelID || sess.spSession == nil {
		return
	}
	qc, ok := sess.spSession.(audioQualityController)
	if !ok || qc == nil {
		return
	}
	newCap := clampBitrateToChannel(audio.DefaultOpusBitrate, ac.Bitrate())
	cur := qc.AudioBitrate()
	prevCap := 0
	if e.OldChannel != nil {
		if oldAC, ok := e.OldChannel.(discord.GuildAudioChannel); ok && oldAC.Bitrate() > 0 {
			prevCap = clampBitrateToChannel(audio.DefaultOpusBitrate, oldAC.Bitrate())
		}
	}
	if cur > newCap || (prevCap > 0 && cur == prevCap && newCap != prevCap) {
		if err := qc.SetAudioBitrate(newCap); err == nil {
			b.log.Info("updated Opus bitrate after Discord voice channel bitrate change",
				slog.String("guild_id", e.GuildID.String()),
				slog.String("channel_id", e.ChannelID.String()),
				slog.Int("opus_bitrate_bps", newCap),
			)
		}
	}
}
