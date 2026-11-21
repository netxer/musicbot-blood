package discordbot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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

	"musicbot/internal/config"
	"musicbot/internal/spotify"
)

const (
	voiceConnectTimeout = 15 * time.Second
	spotifyCallTimeout  = 5 * time.Second
	spotifyGreenColor   = 0x1DB954
	amberAlertColor     = 0xF59E0B
	invitePermissions   = discord.PermissionViewChannel | discord.PermissionConnect | discord.PermissionSpeak
)

// InviteURL returns the Discord OAuth2 URL to add the bot with voice permissions to a server.
func InviteURL(appID snowflake.ID) string {
	return fmt.Sprintf(
		"https://discord.com/oauth2/authorize?client_id=%s&permissions=%d&integration_type=0&scope=bot%%20applications.commands",
		appID,
		uint64(invitePermissions),
	)
}

// AudioProviderFactory supplies fresh OpusFrameProvider instances for voice connections.
type AudioProviderFactory interface {
	NewFrameProvider() voice.OpusFrameProvider
}

// Bot manages the Discord gateway, slash commands, voice connections, and Spotify session lock.
type Bot struct {
	cfg     *config.Config
	access  *AccessControl
	spotify spotify.Controller
	audio   AudioProviderFactory
	log     *slog.Logger
	client  *bot.Client

	opMu sync.Mutex // serializes voice join/leave/auto-leave transitions

	stateMu         sync.Mutex
	activeGuildID   snowflake.ID
	activeChannelID snowflake.ID
	activeConn      voice.Conn
	activeProvider  voice.OpusFrameProvider
}

// New creates a configured DisGo bot with DAVE E2EE voice support and caches enabled.
func New(cfg *config.Config, sp spotify.Controller, audioFactory AudioProviderFactory, log *slog.Logger) (*Bot, error) {
	if log == nil {
		log = slog.Default()
	}
	b := &Bot{
		cfg:     cfg,
		access:  NewAccessControl(cfg.GuildIDs, cfg.AllowedUserIDs, cfg.AllowedRoleIDs),
		spotify: sp,
		audio:   audioFactory,
		log:     log.With("component", "discordbot"),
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
		),
		bot.WithEventListenerFunc(b.onApplicationCommand),
		bot.WithEventListenerFunc(b.onVoiceStateUpdate),
	)
	if err != nil {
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

// Close disconnects any active voice session, pauses Spotify, and closes the Discord client.
func (b *Bot) Close(ctx context.Context) {
	conn, provider := b.clearActiveSession()
	if conn != nil || provider != nil {
		b.finishDisconnect(ctx, conn, provider, "bot shutting down")
	}
	b.client.Close(ctx)
}

func (b *Bot) registerCommands() error {
	minVol := 0
	maxVol := 100
	commands := []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "join",
			Description: "Join your voice channel and stream Spotify Connect audio",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionBool{
					Name:        "force",
					Description: "Move the bot here even if it is active in another server",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "leave",
			Description: "Leave the voice channel and pause Spotify playback",
		},
		discord.SlashCommandCreate{
			Name:        "volume",
			Description: "Set Spotify Connect playback volume (0-100%)",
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
			Description: "Show Spotify Connect, current track, and voice connection status",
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
	case "join":
		go b.handleJoin(e, guildID, userID, roleIDs, perms)
	case "leave":
		go b.handleLeave(e, guildID, userID, roleIDs)
	case "volume":
		go b.handleVolume(e, guildID, userID, roleIDs)
	case "status":
		go b.handleStatus(e, guildID, userID, roleIDs)
	case "invite":
		go b.handleInvite(e, userID, roleIDs)
	}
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
	force := e.SlashCommandInteractionData().Bool("force")

	activeGuild, activeChannel := b.activeLocation()
	if activeGuild == guildID && activeChannel == targetChannelID {
		b.replyEphemeral(e, fmt.Sprintf("Already connected to <#%s>.", targetChannelID))
		return
	}
	if activeGuild != 0 && activeGuild != guildID {
		if !force {
			b.replyEphemeral(e, "I'm currently active in another server. Wait until that session ends, or run `/join force:true` to move me here.")
			return
		}
		if !b.access.CanForceTakeover(userID, roleIDs, perms) {
			b.replyEphemeral(e, "You don't have permission to force-move the bot from another server.")
			return
		}
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /join interaction", slog.Any("err", err))
		return
	}

	b.opMu.Lock()
	defer b.opMu.Unlock()

	// Re-check session lock under opMu in case another /join completed while waiting.
	activeGuild, activeChannel = b.activeLocation()
	if activeGuild == guildID && activeChannel == targetChannelID {
		b.updateDeferredText(e, fmt.Sprintf("Already connected to <#%s>.", targetChannelID))
		return
	}
	if activeGuild != 0 && activeGuild != guildID && !force {
		b.updateDeferredText(e, "I'm currently active in another server. Wait until that session ends, or run `/join force:true` to move me here.")
		return
	}

	if oldConn, oldProvider := b.clearActiveSession(); oldConn != nil || oldProvider != nil {
		if oldProvider != nil {
			oldProvider.Close()
		}
		if oldConn != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
			oldConn.Close(closeCtx)
			cancel()
		}
	}

	conn := b.client.VoiceManager.CreateConn(guildID)
	connectCtx, cancel := context.WithTimeout(context.Background(), voiceConnectTimeout)
	defer cancel()

	if err := conn.Open(connectCtx, targetChannelID, false, true); err != nil {
		b.log.Error("failed to open voice connection", slog.Any("err", err), slog.String("guild_id", guildID.String()), slog.String("channel_id", targetChannelID.String()))
		closeCtx, closeCancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		conn.Close(closeCtx)
		closeCancel()
		b.updateDeferredText(e, fmt.Sprintf("Failed to join <#%s>: %v", targetChannelID, err))
		return
	}

	provider := b.audio.NewFrameProvider()
	conn.SetOpusFrameProvider(provider)

	b.stateMu.Lock()
	b.activeGuildID = guildID
	b.activeChannelID = targetChannelID
	b.activeConn = conn
	b.activeProvider = provider
	b.stateMu.Unlock()

	msg := fmt.Sprintf("Joined <#%s>. Select **%s** in Spotify to start streaming.", targetChannelID, b.spotify.DeviceName())
	if b.spotify.AuthPrompt() != nil {
		msg += "\nSpotify isn't linked yet — run `/status` to complete Device Auth pairing."
	}
	b.updateDeferredText(e, msg)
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

	activeGuild, _ := b.activeLocation()
	if activeGuild == 0 {
		b.replyEphemeral(e, "I'm not connected to a voice channel.")
		return
	}
	if activeGuild != guildID {
		b.replyEphemeral(e, "I'm currently connected in another server.")
		return
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /leave interaction", slog.Any("err", err))
		return
	}

	b.opMu.Lock()
	defer b.opMu.Unlock()

	activeGuild, _ = b.activeLocation()
	if activeGuild != guildID {
		b.updateDeferredText(e, "No longer connected to a voice channel in this server.")
		return
	}

	conn, provider := b.clearActiveSession()
	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	b.finishDisconnectLocked(ctx, conn, provider, "user ran /leave")

	b.updateDeferredText(e, "Left the voice channel and paused Spotify playback.")
}

func (b *Bot) handleVolume(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	activeGuild, _ := b.activeLocation()
	if activeGuild != 0 && activeGuild != guildID {
		b.replyEphemeral(e, "I'm currently active in another server.")
		return
	}

	percent := e.SlashCommandInteractionData().Int("percent")
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /volume interaction", slog.Any("err", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	if err := b.spotify.SetVolume(ctx, percent); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not update Spotify volume: %v", err))
		return
	}
	b.updateDeferredText(e, fmt.Sprintf("Spotify volume set to **%d%%**.", percent))
}

func (b *Bot) handleStatus(
	e *events.ApplicationCommandInteractionCreate,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if auth := b.spotify.AuthPrompt(); auth != nil {
		if !b.access.IsMemberAuthorized(userID, roleIDs) {
			b.replyEphemeral(e, "Spotify is waiting for an authorized user to complete Device Auth pairing.")
			return
		}
		embed := discord.Embed{
			Title:       "Spotify Device Pairing Required",
			Description: fmt.Sprintf("Open **%s** and enter code **`%s`**.\nExpires <t:%d:R>.", auth.URL, auth.Code, auth.ExpiresAt.Unix()),
			Color:       amberAlertColor,
		}
		if err := e.CreateMessage(discord.MessageCreate{
			Embeds: []discord.Embed{embed},
			Flags:  discord.MessageFlagEphemeral,
		}); err != nil {
			b.log.Warn("failed to send auth prompt status", slog.Any("err", err))
		}
		return
	}

	if err := e.DeferCreateMessage(false); err != nil {
		b.log.Warn("failed to defer /status interaction", slog.Any("err", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	st, err := b.spotify.Status(ctx)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Failed to query Spotify status: %v", err))
		return
	}

	inlineTrue := true
	voiceText := "Not connected"
	activeGuild, activeChannel := b.activeLocation()
	if activeGuild == guildID && activeChannel != 0 {
		voiceText = fmt.Sprintf("<#%s>", activeChannel)
	} else if activeGuild != 0 {
		voiceText = "Active in another server"
	}

	playbackState := "Waiting for Spotify login"
	if st.Connected {
		switch {
		case st.Stopped || st.Track == nil:
			playbackState = "Idle / Stopped"
		case st.Paused:
			playbackState = "Paused"
		case st.Buffering:
			playbackState = "Buffering"
		default:
			playbackState = "Playing"
		}
	}

	fields := []discord.EmbedField{
		{Name: "Spotify Device", Value: st.DeviceName, Inline: &inlineTrue},
		{Name: "State", Value: playbackState, Inline: &inlineTrue},
		{Name: "Voice", Value: voiceText, Inline: &inlineTrue},
	}

	if st.Connected {
		if st.Username != "" {
			fields = append(fields, discord.EmbedField{Name: "Account", Value: st.Username, Inline: &inlineTrue})
		}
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

	embed := discord.Embed{
		Title:  "Spotify Connect Status",
		Color:  spotifyGreenColor,
		Fields: fields,
	}

	if st.Track != nil {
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
	b.stateMu.Lock()
	activeGuild := b.activeGuildID
	activeChannel := b.activeChannelID
	if activeGuild == 0 || e.VoiceState.GuildID != activeGuild {
		b.stateMu.Unlock()
		return
	}

	selfID := b.client.ID()
	if selfID == 0 {
		selfID = b.client.ApplicationID
	}
	if e.VoiceState.UserID == selfID {
		if e.VoiceState.ChannelID == nil {
			conn := b.activeConn
			provider := b.activeProvider
			b.activeGuildID = 0
			b.activeChannelID = 0
			b.activeConn = nil
			b.activeProvider = nil
			b.stateMu.Unlock()
			go b.finishDisconnect(context.Background(), conn, provider, "bot disconnected from voice")
			return
		}
		activeChannel = *e.VoiceState.ChannelID
		b.activeChannelID = activeChannel
	}

	if b.countHumanListeners(activeGuild, activeChannel, selfID) > 0 {
		b.stateMu.Unlock()
		return
	}

	conn := b.activeConn
	provider := b.activeProvider
	b.activeGuildID = 0
	b.activeChannelID = 0
	b.activeConn = nil
	b.activeProvider = nil
	b.stateMu.Unlock()

	go b.finishDisconnect(context.Background(), conn, provider, "voice channel empty")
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

func (b *Bot) activeLocation() (snowflake.ID, snowflake.ID) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	return b.activeGuildID, b.activeChannelID
}

func (b *Bot) clearActiveSession() (voice.Conn, voice.OpusFrameProvider) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	conn := b.activeConn
	provider := b.activeProvider
	b.activeGuildID = 0
	b.activeChannelID = 0
	b.activeConn = nil
	b.activeProvider = nil
	return conn, provider
}

func (b *Bot) finishDisconnect(parentCtx context.Context, conn voice.Conn, provider voice.OpusFrameProvider, reason string) {
	b.opMu.Lock()
	defer b.opMu.Unlock()

	ctx, cancel := context.WithTimeout(parentCtx, spotifyCallTimeout)
	defer cancel()
	b.finishDisconnectLocked(ctx, conn, provider, reason)
}

func (b *Bot) finishDisconnectLocked(ctx context.Context, conn voice.Conn, provider voice.OpusFrameProvider, reason string) {
	if provider != nil {
		provider.Close()
	}
	if conn != nil {
		conn.Close(ctx)
	}
	// Only pause Spotify if another server hasn't already claimed the stream.
	if activeGuild, _ := b.activeLocation(); activeGuild == 0 {
		if err := b.spotify.Pause(ctx); err != nil {
			b.log.Warn("failed to pause spotify on disconnect", slog.String("reason", reason), slog.Any("err", err))
		} else {
			b.log.Info("disconnected voice and paused spotify", slog.String("reason", reason))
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
