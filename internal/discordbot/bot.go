package discordbot

import (
	"context"
	"errors"
	"fmt"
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
	spotifyQueueTimeout   = 25 * time.Second
	spotifyStartTimeout   = 35 * time.Second
	spotifyResumeTimeout  = 20 * time.Second
	spotifyLinkTimeout    = 20 * time.Second
	emptyLeaveGracePeriod = 30 * time.Second
	stateDBTimeout        = 3 * time.Second
	maxRestoreAge         = 6 * time.Hour
	spotifyGreenColor     = 0x1DB954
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
	resolver  mediaResolver
	extPlayer externalPlayer
	log       *slog.Logger
	client    *bot.Client
	sessions  *sessionRegistry

	shuttingDown   atomic.Bool
	restoreCtx     context.Context
	restoreCancel  context.CancelFunc
	restoreMu      sync.Mutex
	restoredGuilds map[snowflake.ID]bool

	emptyLeaveDelay time.Duration
	leaveTimerMu    sync.Mutex
	leaveTimers     map[snowflake.ID]*time.Timer
	leaveTimerGen   map[snowflake.ID]uint64
	listenerCounter func(guildID, channelID, selfID snowflake.ID) int

	sendersMu sync.Mutex
	senders   map[voice.OpusFrameProvider]*monotonicAudioSender

	opMu sync.Mutex // serializes voice/Spotify session lifecycle transitions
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
	b := &Bot{
		cfg:             cfg,
		access:          NewAccessControl(cfg.GuildIDs, cfg.AllowedUserIDs, cfg.AllowedRoleIDs),
		spotify:         spManager,
		store:           store,
		resolver:        media.NewResolver(cookiesPath),
		extPlayer:       media.NewPulsePlayer(cookiesPath, log),
		log:             log.With("component", "discordbot"),
		sessions:        newSessionRegistry(),
		restoreCtx:      restoreCtx,
		restoreCancel:   restoreCancel,
		restoredGuilds:  make(map[snowflake.ID]bool),
		emptyLeaveDelay: emptyLeaveGracePeriod,
		leaveTimers:     make(map[snowflake.ID]*time.Timer),
		leaveTimerGen:   make(map[snowflake.ID]uint64),
		senders:         make(map[voice.OpusFrameProvider]*monotonicAudioSender),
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
		bot.WithEventListenerFunc(b.onApplicationCommand),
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
	b.log.Info("add bot to a Discord server", slog.String("invite_url", b.InviteURL()))
	return nil
}

// InviteURL returns the OAuth2 invite link for this bot's Discord application ID.
func (b *Bot) InviteURL() string {
	return InviteURL(b.client.ApplicationID)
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

	b.client.Close(ctx)
}

func (b *Bot) registerCommands() error {
	minVol := 0
	maxVol := 100
	minBenchCount := 1
	maxBenchCount := 10
	minQueuePos := 1
	commands := []discord.ApplicationCommandCreate{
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
			Name:        "join",
			Description: "Join your voice channel using your linked Spotify account",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionBool{
					Name:        "force",
					Description: "Switch this server's Spotify host or move your active stream from another server",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "leave",
			Description: "Leave this server's voice channel and disconnect Spotify",
		},
		discord.SlashCommandCreate{
			Name:        "que",
			Description: "Add a Spotify, YouTube, or SoundCloud link (or search query) to the queue",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "song",
					Description: "Spotify, YouTube, or SoundCloud URL, or a YouTube search query",
					Required:    true,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "queue",
			Description: "View the currently playing song and upcoming queue",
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
			Name:        "clear",
			Description: "Clear all upcoming songs from the queue",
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
			Description: "Set Spotify playback volume for this server (0-100%)",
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
			Name:        "status",
			Description: "Show this server's playback status and your Spotify link status",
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
			Description: "Get the link to add this bot to a Discord server",
		},
	}

	if len(b.cfg.GuildIDs) > 0 {
		for _, gid := range b.cfg.GuildIDs {
			if _, err := b.client.Rest.SetGuildCommands(b.client.ApplicationID, gid, commands); err != nil {
				return fmt.Errorf("set guild commands for %s: %w", gid, err)
			}
		}
		b.log.Info("registered guild slash commands", slog.Int("guild_count", len(b.cfg.GuildIDs)))
		return nil
	}

	if _, err := b.client.Rest.SetGlobalCommands(b.client.ApplicationID, commands); err != nil {
		return fmt.Errorf("set global commands: %w", err)
	}
	b.log.Info("registered global slash commands")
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
	case "join":
		go b.handleJoin(e, guildID, userID, roleIDs, perms)
	case "leave":
		go b.handleLeave(e, guildID, userID, roleIDs)
	case "que":
		go b.handleQue(e, guildID, userID, roleIDs)
	case "queue":
		go b.handleQueue(e, guildID, userID, roleIDs)
	case "remove":
		go b.handleRemove(e, guildID, userID, roleIDs)
	case "clear":
		go b.handleClear(e, guildID, userID, roleIDs)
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

	ls, err := b.spotify.LinkStatus(userID.String())
	if err != nil {
		b.replyEphemeral(e, fmt.Sprintf("Could not check your Spotify link status: %v", err))
		return
	}
	if !ls.Linked {
		b.replyEphemeral(e, "You haven't linked Spotify yet. Run `/link` first to connect your Spotify Premium account.")
		return
	}

	force := e.SlashCommandInteractionData().Bool("force")

	if guildSess, hasGuild := b.sessions.GetByGuild(guildID); hasGuild {
		if guildSess.ownerUserID == userID && guildSess.channelID == targetChannelID {
			b.replyEphemeral(e, fmt.Sprintf("Already connected to <#%s>.", targetChannelID))
			return
		}
		if guildSess.ownerUserID != userID {
			if !force {
				b.replyEphemeral(e, fmt.Sprintf("This server already has an active Spotify session hosted by <@%s>. Wait until it ends, or run `/join force:true` to switch to your Spotify account.", guildSess.ownerUserID))
				return
			}
			if !b.access.CanForceTakeover(userID, roleIDs, perms) {
				b.replyEphemeral(e, "You don't have permission to force-switch another user's session.")
				return
			}
		}
	}

	if userSess, hasUser := b.sessions.GetByUser(userID); hasUser && userSess.guildID != guildID && !force {
		b.replyEphemeral(e, "Your Spotify account is already streaming in another server. Run `/leave` there first, or run `/join force:true` to move your stream here.")
		return
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /join interaction", slog.Any("err", err))
		return
	}

	b.opMu.Lock()
	defer b.opMu.Unlock()

	ls, err = b.spotify.LinkStatus(userID.String())
	if err != nil || !ls.Linked {
		b.updateDeferredText(e, "You haven't linked Spotify yet. Run `/link` first to connect your Spotify Premium account.")
		return
	}

	guildSess, hasGuild := b.sessions.GetByGuild(guildID)
	if hasGuild && guildSess.ownerUserID == userID {
		if guildSess.channelID == targetChannelID {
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
			b.updateDeferredText(e, fmt.Sprintf("This server already has an active Spotify session hosted by <@%s>. Wait until it ends, or run `/join force:true` to switch to your Spotify account.", guildSess.ownerUserID))
			return
		}
		if !b.access.CanForceTakeover(userID, roleIDs, perms) {
			b.updateDeferredText(e, "You don't have permission to force-switch another user's session.")
			return
		}
	}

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

	if hasGuild {
		if popped, ok := b.sessions.PopByGuild(guildID); ok {
			b.cancelEmptyLeave(popped.guildID)
			b.deleteSavedSession(popped.guildID)
			closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
			b.teardownSession(closeCtx, popped, "switched server host via /join force")
			cancel()
		}
	}

	startCtx, startCancel := context.WithTimeout(context.Background(), spotifyStartTimeout)
	spSess, err := b.spotify.StartSession(startCtx, userID.String(), guildID.String())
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
			b.updateDeferredText(e, fmt.Sprintf("Failed to start Spotify Connect session: %v", err))
		}
		return
	}

	conn := b.client.VoiceManager.CreateConn(guildID)
	connectCtx, connectCancel := context.WithTimeout(context.Background(), voiceConnectTimeout)
	err = conn.Open(connectCtx, targetChannelID, false, true)
	connectCancel()
	if err != nil {
		b.log.Error("failed to open voice connection", slog.Any("err", err), slog.String("guild_id", guildID.String()), slog.String("channel_id", targetChannelID.String()))
		closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		conn.Close(closeCtx)
		_ = spSess.Close(closeCtx)
		cancel()
		b.updateDeferredText(e, fmt.Sprintf("Failed to join <#%s>: %v", targetChannelID, err))
		return
	}

	provider := spSess.NewFrameProvider()
	conn.SetOpusFrameProvider(provider)
	b.syncSessionChannelBitrate(targetChannelID, spSess)

	tracker := b.newGuildBenchmarkTracker(guildID, spSess, provider)
	queueCoord := b.newGuildQueueCoordinator(guildID, b.cfg.SpotifyInitialVolume, spSess)
	b.cancelEmptyLeave(guildID)
	b.sessions.Set(guildSession{
		guildID:     guildID,
		channelID:   targetChannelID,
		ownerUserID: userID,
		conn:        conn,
		provider:    provider,
		spSession:   spSess,
		benchmark:   tracker,
		queue:       queueCoord,
	})
	b.saveNewSession(guildID, targetChannelID, userID, b.cfg.SpotifyInitialVolume)
	b.attachSessionHooks(guildID, spSess, tracker, queueCoord)

	b.updateDeferredText(
		e,
		fmt.Sprintf("Joined <#%s> using <@%s>'s Spotify. Select **%s** in Spotify to start streaming.", targetChannelID, userID, spSess.DeviceName()),
	)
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

	b.opMu.Lock()
	defer b.opMu.Unlock()

	sess, ok := b.sessions.PopByGuild(guildID)
	if !ok {
		b.updateDeferredText(e, "No longer connected to a voice channel in this server.")
		return
	}

	b.cancelEmptyLeave(guildID)
	b.deleteSavedSession(guildID)
	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	if sess.queue != nil {
		_, _ = sess.queue.Clear(ctx)
	}
	b.teardownSession(ctx, sess, "user ran /leave")
	cancel()

	b.updateDeferredText(e, "Left the voice channel and disconnected this server's Spotify session.")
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
	ctx, cancel := context.WithTimeout(context.Background(), spotifyQueueTimeout)
	defer cancel()

	if sess.queue != nil {
		res, err := sess.queue.EnqueueInput(ctx, song, userID.String())
		if err != nil {
			switch {
			case errors.Is(err, spotify.ErrAuthExpired):
				b.updateDeferredText(e, "Your Spotify login expired or was revoked. Run `/unlink` and then `/link` to reconnect.")
			case errors.Is(err, spotify.ErrPremiumRequired):
				b.updateDeferredText(e, "Spotify Premium is required to queue or control playback.")
			default:
				b.updateDeferredText(e, fmt.Sprintf("Could not queue song: %v", err))
			}
			return
		}

		label := formatQueueItemDisplay(&res.Item)
		srcLabel := media.Source(res.Item.Source).Label()
		if res.StartedNow {
			b.updateDeferredText(e, fmt.Sprintf("Now playing %s (%s).", label, srcLabel))
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("Queued %s (%s) at position **#%d**. It will play after the current song finishes.", label, srcLabel, res.QueuePosition))
		return
	}

	res, err := sess.spSession.Queue(ctx, song)
	if err != nil {
		switch {
		case errors.Is(err, spotify.ErrAuthExpired):
			b.updateDeferredText(e, "Your Spotify login expired or was revoked. Run `/unlink` and then `/link` to reconnect.")
		case errors.Is(err, spotify.ErrPremiumRequired):
			b.updateDeferredText(e, "Spotify Premium is required to queue or control playback.")
		default:
			b.updateDeferredText(e, fmt.Sprintf("Could not queue song: %v", err))
		}
		return
	}

	label := formatQueuedTrack(res)
	if res.StartedDirect {
		b.updateDeferredText(e, fmt.Sprintf("Started playing %s.", label))
		return
	}
	b.updateDeferredText(e, fmt.Sprintf("Added %s to the queue.", label))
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
	sess, ok := b.requireActiveGuildSession(e, guildID, userID, roleIDs, "queue")
	if !ok {
		return
	}
	if sess.queue == nil {
		b.updateDeferredText(e, "Queue tracking is unavailable on this session.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()

	view, err := sess.queue.View(ctx)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not load queue: %v", err))
		return
	}

	var desc strings.Builder
	if view.ExternalPlaying != nil {
		srcLabel := media.Source(view.ExternalPlaying.Item.Source).Label()
		durText := formatDurationMs(view.ExternalPlaying.PositionMs)
		if view.ExternalPlaying.Item.DurationMs > 0 {
			durText += " / " + formatDurationMs(view.ExternalPlaying.Item.DurationMs)
		}
		desc.WriteString(fmt.Sprintf("**Now Playing [%s]:** %s (`%s`)\n\n",
			srcLabel,
			formatItemTitle(&view.ExternalPlaying.Item),
			durText,
		))
	} else if st, stErr := sess.spSession.Status(ctx); stErr == nil && st != nil && !st.Stopped && st.Track != nil {
		artists := strings.Join(st.Track.Artists, ", ")
		titleLine := fmt.Sprintf("**%s**", st.Track.Name)
		if artists != "" {
			titleLine += " — " + artists
		}
		stateTag := "Spotify"
		if st.Paused {
			stateTag = "Spotify · Paused"
		}
		desc.WriteString(fmt.Sprintf("**Now Playing [%s]:** %s (`%s / %s`)\n\n",
			stateTag,
			titleLine,
			formatDurationMs(st.Track.PositionMs),
			formatDurationMs(int64(st.Track.DurationMs)),
		))
	} else {
		desc.WriteString("**Now Playing:** Idle\n\n")
	}

	if len(view.Upcoming) == 0 {
		desc.WriteString("*The queue is currently empty.* Use `/que` to add Spotify, YouTube, or SoundCloud songs.")
	} else {
		desc.WriteString(fmt.Sprintf("**Up Next (%d):**\n", len(view.Upcoming)))
		for i, item := range view.Upcoming {
			srcLabel := media.Source(item.Source).Label()
			req := ""
			if item.RequestedBy != "" {
				req = fmt.Sprintf(" · <@%s>", item.RequestedBy)
			}
			line := fmt.Sprintf("%d. `[%s]` %s%s\n", i+1, srcLabel, formatQueueItemDisplay(&item), req)
			if desc.Len()+len(line) > 3800 {
				desc.WriteString(fmt.Sprintf("*…and %d more*\n", len(view.Upcoming)-i))
				break
			}
			desc.WriteString(line)
		}
	}

	if view.WillResumeSpot {
		desc.WriteString("\n*Spotify playback will resume automatically after the queue finishes.*")
	}

	embed := discord.Embed{
		Title:       "Playback Queue",
		Description: strings.TrimSpace(desc.String()),
		Color:       spotifyGreenColor,
	}
	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}); err != nil {
		b.log.Warn("failed to update /queue response", slog.Any("err", err))
	}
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
			b.updateDeferredText(e, fmt.Sprintf("Could not skip to the next song: %v", err))
			return
		}
		b.updateDeferredText(e, msg)
		return
	}
	if err := sess.spSession.Next(ctx); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not skip to the next song: %v", err))
		return
	}
	b.updateDeferredText(e, "Skipped to the next song.")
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
			b.updateDeferredText(e, fmt.Sprintf("Could not go back to the previous song: %v", err))
			return
		}
		b.updateDeferredText(e, msg)
		return
	}
	if err := sess.spSession.Previous(ctx); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not go back to the previous song: %v", err))
		return
	}
	b.updateDeferredText(e, "Went back to the previous song.")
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
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("Could not update volume: %v", err))
		return
	}
	b.persistSessionSnapshot(guildID, sess.spSession, percent)
	b.updateDeferredText(e, fmt.Sprintf("Volume set to **%d%%**.", percent))
}

func (b *Bot) handleStatus(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
) {
	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /status interaction", slog.Any("err", err))
		return
	}

	inlineTrue := true
	linkSt, linkErr := b.spotify.LinkStatus(userID.String())
	linkText := "Not linked (run `/link`)"
	if linkErr != nil {
		linkText = "Unavailable"
	} else if linkSt.Linked {
		if linkSt.Username != "" {
			linkText = fmt.Sprintf("Linked (`%s`)", linkSt.Username)
		} else {
			linkText = "Linked"
		}
	} else if linkSt.Pending {
		linkText = "Pairing in progress (run `/link`)"
	}

	sess, hasSess := b.sessions.GetByGuild(guildID)
	if !hasSess {
		embed := discord.Embed{
			Title: "Spotify Connect Status",
			Color: spotifyGreenColor,
			Fields: []discord.EmbedField{
				{Name: "Server Session", Value: "Idle — run `/join` in a voice channel", Inline: &inlineTrue},
				{Name: "Your Spotify", Value: linkText, Inline: &inlineTrue},
			},
		}
		if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
			Embeds: &[]discord.Embed{embed},
		}); err != nil {
			b.log.Warn("failed to update /status response", slog.Any("err", err))
		}
		return
	}

	var extNP *ExternalNowPlaying
	if sess.queue != nil {
		extNP = sess.queue.ExternalStatus()
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	st, err := sess.spSession.Status(ctx)
	if err != nil && extNP == nil {
		b.updateDeferredText(e, fmt.Sprintf("Failed to query playback status: %v", err))
		return
	}

	playbackState := "Connecting"
	if extNP != nil {
		playbackState = "Playing (" + media.Source(extNP.Item.Source).Label() + ")"
	} else if st != nil && st.Connected {
		switch {
		case st.Stopped || st.Track == nil:
			playbackState = "Idle / Stopped"
		case st.Paused:
			playbackState = "Paused"
		case st.Buffering:
			playbackState = "Buffering"
		default:
			playbackState = "Playing (Spotify)"
		}
	}

	deviceName := b.cfg.SpotifyDeviceName
	if st != nil && st.DeviceName != "" {
		deviceName = st.DeviceName
	}

	fields := []discord.EmbedField{
		{Name: "Voice", Value: fmt.Sprintf("<#%s>", sess.channelID), Inline: &inlineTrue},
		{Name: "Host", Value: fmt.Sprintf("<@%s>", sess.ownerUserID), Inline: &inlineTrue},
		{Name: "Spotify Device", Value: deviceName, Inline: &inlineTrue},
		{Name: "State", Value: playbackState, Inline: &inlineTrue},
	}

	if extNP != nil {
		fields = append(fields, discord.EmbedField{
			Name:   "Volume",
			Value:  fmt.Sprintf("%d%%", extNP.Volume),
			Inline: &inlineTrue,
		})
	} else if st != nil && st.Connected {
		maxSteps := st.VolumeSteps
		if maxSteps == 0 {
			maxSteps = 100
		}
		volPct := (st.Volume * 100) / maxSteps
		fields = append(fields, discord.EmbedField{
			Name:   "Volume",
			Value:  fmt.Sprintf("%d%%", volPct),
			Inline: &inlineTrue,
		})
	}
	if qs, ok := b.store.(QueueStore); ok && qs != nil {
		if qCount, qErr := qs.QueueCount(ctx, guildID.String()); qErr == nil && qCount > 0 {
			fields = append(fields, discord.EmbedField{
				Name:   "Queue",
				Value:  fmt.Sprintf("%d song(s) (`/queue`)", qCount),
				Inline: &inlineTrue,
			})
		}
	}
	fields = append(fields, discord.EmbedField{Name: "Your Spotify", Value: linkText, Inline: &inlineTrue})
	if qc, ok := sess.spSession.(audioQualityController); ok {
		qText := audio.QualityLabel(qc.AudioBitrate())
		if chBitrate := b.voiceChannelBitrate(sess.channelID); chBitrate > 0 {
			qText = fmt.Sprintf("%s (channel cap %d kbps)", qText, chBitrate/1000)
		}
		fields = append(fields, discord.EmbedField{
			Name:   "Quality",
			Value:  qText,
			Inline: &inlineTrue,
		})
	}
	if st != nil && st.LastError != "" && extNP == nil {
		fields = append(fields, discord.EmbedField{Name: "Playback Notice", Value: st.LastError})
	}

	embed := discord.Embed{
		Title:  "Music Bot Status",
		Color:  spotifyGreenColor,
		Fields: fields,
	}

	if extNP != nil {
		durStr := formatDurationMs(extNP.PositionMs)
		if extNP.Item.DurationMs > 0 {
			durStr += " / " + formatDurationMs(extNP.Item.DurationMs)
		}
		artist := extNP.Item.Artist
		if artist == "" {
			artist = media.Source(extNP.Item.Source).Label()
		}
		embed.Description = fmt.Sprintf("**%s** — %s\n*Source:* %s (`%s`)",
			extNP.Item.Title,
			artist,
			media.Source(extNP.Item.Source).Label(),
			durStr,
		)
		if extNP.Item.ThumbnailURL != "" {
			embed.Thumbnail = &discord.EmbedResource{URL: extNP.Item.ThumbnailURL}
		}
	} else if st != nil && st.Track != nil {
		artists := strings.Join(st.Track.Artists, ", ")
		if artists == "" {
			artists = "Unknown Artist"
		}
		embed.Description = fmt.Sprintf("**%s** — %s\n*Album:* %s (`%s / %s`)",
			st.Track.Name,
			artists,
			st.Track.Album,
			formatDurationMs(st.Track.PositionMs),
			formatDurationMs(int64(st.Track.DurationMs)),
		)
		if st.Track.AlbumCoverURL != "" {
			embed.Thumbnail = &discord.EmbedResource{URL: st.Track.AlbumCoverURL}
		}
	}

	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}); err != nil {
		b.log.Warn("failed to update /status response", slog.Any("err", err))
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
		return
	}
	b.replyPublic(
		e,
		fmt.Sprintf("Audio quality switched live to **%s**.", audio.QualityLabel(targetBitrate)),
	)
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
			"%d. %s [%s]\n`Wall %s / Spotify %s (Exp %s)` • Drift `%+dms` (`%.3fx`) • End `%s`\n`Frames %d/%d` • Underruns `%d` • Drops `%d` • Gap `R:%dms S:%d-%dms` • Q `%d-%d` • CPU `%.1f%%/%.1f%%` (<t:%d:R>)\n\n",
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

func (b *Bot) handleInvite(
	e *events.ApplicationCommandInteractionCreate,
	userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	msg := fmt.Sprintf("Use this link to add the bot to a Discord server:\n%s", b.InviteURL())
	if len(b.cfg.GuildIDs) > 0 {
		msg += "\n\nNote: `GUILD_IDS` is currently set, so add the new server ID to `GUILD_IDS` (or clear `GUILD_IDS`) for commands to work there."
	}
	b.replyEphemeral(e, msg)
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
			b.deleteSavedSession(guildID)
			if popped, exists := b.sessions.PopByGuild(guildID); exists {
				go b.teardownWithLock(popped, "bot disconnected from voice")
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

	b.deleteSavedSession(guildID)
	popped, ok := b.sessions.PopByGuild(guildID)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	b.teardownSession(ctx, popped, "voice channel empty after grace period")
	cancel()
}

func (b *Bot) onGuildReady(e *events.GuildReady) {
	if b.store == nil || b.shuttingDown.Load() {
		return
	}
	if !b.markRestoreAttempted(e.GuildID) {
		return
	}
	go b.tryRestoreGuild(e.GuildID)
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
	if _, hasUser := b.sessions.GetByUser(ownerUserID); hasUser {
		b.opMu.Unlock()
		return
	}

	ls, err := b.spotify.LinkStatus(saved.OwnerUserID)
	if err != nil || !ls.Linked {
		b.opMu.Unlock()
		b.deleteSavedSession(guildID)
		return
	}

	startCtx, startCancel := context.WithTimeout(b.restoreCtx, spotifyStartTimeout)
	spSess, err := b.spotify.StartSession(startCtx, saved.OwnerUserID, guildID.String())
	startCancel()
	if err != nil {
		b.opMu.Unlock()
		if errors.Is(err, spotify.ErrNotLinked) || errors.Is(err, spotify.ErrAuthExpired) || errors.Is(err, spotify.ErrPremiumRequired) {
			b.deleteSavedSession(guildID)
		}
		b.log.Warn("failed restoring Spotify session on startup", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return
	}

	conn := b.client.VoiceManager.CreateConn(guildID)
	connectCtx, connectCancel := context.WithTimeout(b.restoreCtx, voiceConnectTimeout)
	err = conn.Open(connectCtx, channelID, false, true)
	connectCancel()
	if err != nil {
		b.opMu.Unlock()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		conn.Close(closeCtx)
		_ = spSess.Close(closeCtx)
		closeCancel()
		b.log.Warn("failed rejoining Discord voice channel on startup", slog.String("guild_id", guildID.String()), slog.String("channel_id", channelID.String()), slog.Any("err", err))
		return
	}

	provider := spSess.NewFrameProvider()
	conn.SetOpusFrameProvider(provider)
	b.syncSessionChannelBitrate(channelID, spSess)

	tracker := b.newGuildBenchmarkTracker(guildID, spSess, provider)
	initVol := b.cfg.SpotifyInitialVolume
	if saved.Volume >= 0 && saved.Volume <= 100 {
		initVol = saved.Volume
	}
	queueCoord := b.newGuildQueueCoordinator(guildID, initVol, spSess)
	b.cancelEmptyLeave(guildID)
	b.sessions.Set(guildSession{
		guildID:     guildID,
		channelID:   channelID,
		ownerUserID: ownerUserID,
		conn:        conn,
		provider:    provider,
		spSession:   spSess,
		benchmark:   tracker,
		queue:       queueCoord,
	})
	shouldResume := saved.WasPlaying && (saved.TrackURI != "" || saved.ContextURI != "")
	if !shouldResume {
		b.attachSessionHooks(guildID, spSess, tracker, queueCoord)
	}
	b.opMu.Unlock()

	b.log.Info(
		"restored voice and Spotify session",
		slog.String("guild_id", guildID.String()),
		slog.String("channel_id", channelID.String()),
		slog.String("owner_user_id", saved.OwnerUserID),
		slog.Bool("was_playing", saved.WasPlaying),
	)

	if saved.Volume >= 0 && saved.Volume <= 100 && saved.Volume != b.cfg.SpotifyInitialVolume {
		volCtx, volCancel := context.WithTimeout(b.restoreCtx, spotifyCallTimeout)
		if err := spSess.SetVolume(volCtx, saved.Volume); err != nil {
			b.log.Warn("failed restoring Spotify volume", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
		volCancel()
	}

	if shouldResume {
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

func (b *Bot) newGuildQueueCoordinator(guildID snowflake.ID, initialVolume int, spSess spotify.Session) *queueCoordinator {
	var qs QueueStore
	if b.store != nil {
		if qStore, ok := b.store.(QueueStore); ok {
			qs = qStore
		}
	}
	return newQueueCoordinator(guildID.String(), initialVolume, qs, spSess, b.resolver, b.extPlayer, b.log)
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
			if tracker != nil {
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
		if tracker != nil {
			tracker.OnState(st)
		}
	})
}

func (b *Bot) saveNewSession(guildID, channelID, userID snowflake.ID, volume int) {
	if b.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateDBTimeout)
	err := b.store.UpsertSession(ctx, state.SavedSession{
		GuildID:     guildID.String(),
		ChannelID:   channelID.String(),
		OwnerUserID: userID.String(),
		Volume:      volume,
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

func buildSavedSession(sess guildSession, st *spotify.Status, defaultVolume int) state.SavedSession {
	vol, ctxURI, trkURI, posMs, wasPlaying := extractPlaybackFields(st, defaultVolume)
	return state.SavedSession{
		GuildID:     sess.guildID.String(),
		ChannelID:   sess.channelID.String(),
		OwnerUserID: sess.ownerUserID.String(),
		Volume:      vol,
		ContextURI:  ctxURI,
		TrackURI:    trkURI,
		PositionMs:  posMs,
		WasPlaying:  wasPlaying,
	}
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

func formatDurationMs(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	totalSec := ms / 1000
	mins := totalSec / 60
	secs := totalSec % 60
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
