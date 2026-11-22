package discordbot

import (
	"context"
	"errors"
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
	voiceConnectTimeout  = 15 * time.Second
	spotifyCallTimeout   = 5 * time.Second
	spotifyQueueTimeout  = 10 * time.Second
	spotifyStartTimeout  = 35 * time.Second
	spotifyLinkTimeout   = 20 * time.Second
	spotifyGreenColor    = 0x1DB954
	invitePermissions    = discord.PermissionViewChannel | discord.PermissionConnect | discord.PermissionSpeak
)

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
	cfg      *config.Config
	access   *AccessControl
	spotify  spotify.Manager
	log      *slog.Logger
	client   *bot.Client
	sessions *sessionRegistry

	opMu sync.Mutex // serializes voice/Spotify session lifecycle transitions
}

// New creates a configured DisGo bot with DAVE E2EE voice support and caches enabled.
func New(cfg *config.Config, spManager spotify.Manager, log *slog.Logger) (*Bot, error) {
	if log == nil {
		log = slog.Default()
	}
	b := &Bot{
		cfg:      cfg,
		access:   NewAccessControl(cfg.GuildIDs, cfg.AllowedUserIDs, cfg.AllowedRoleIDs),
		spotify:  spManager,
		log:      log.With("component", "discordbot"),
		sessions: newSessionRegistry(),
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
				voice.WithConnAudioSenderCreateFunc(newMonotonicAudioSender),
			),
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

// Close disconnects all active server voice/Spotify sessions and closes the Discord client.
func (b *Bot) Close(ctx context.Context) {
	b.opMu.Lock()
	for _, sess := range b.sessions.PopAll() {
		b.teardownSession(ctx, sess, "bot shutting down")
	}
	b.opMu.Unlock()

	b.client.Close(ctx)
}

func (b *Bot) registerCommands() error {
	minVol := 0
	maxVol := 100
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
			Description: "Add a Spotify song or episode link to the playback queue",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "song",
					Description: "Spotify track or episode URL/URI",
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
	case "next":
		go b.handleNext(e, guildID, userID, roleIDs)
	case "previous":
		go b.handlePrevious(e, guildID, userID, roleIDs)
	case "volume":
		go b.handleVolume(e, guildID, userID, roleIDs)
	case "status":
		go b.handleStatus(e, guildID, userID)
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
		b.sessions.UpdateChannel(guildID, targetChannelID)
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
			closeCtx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
			b.teardownSession(closeCtx, popped, "user moved stream to another server")
			cancel()
		}
	}

	if hasGuild {
		if popped, ok := b.sessions.PopByGuild(guildID); ok {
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

	b.sessions.Set(guildSession{
		guildID:     guildID,
		channelID:   targetChannelID,
		ownerUserID: userID,
		conn:        conn,
		provider:    provider,
		spSession:   spSess,
	})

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

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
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

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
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

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	if err := sess.spSession.SetVolume(ctx, percent); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not update Spotify volume: %v", err))
		return
	}
	b.updateDeferredText(e, fmt.Sprintf("Spotify volume set to **%d%%**.", percent))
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

	ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer cancel()
	st, err := sess.spSession.Status(ctx)
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Failed to query Spotify status: %v", err))
		return
	}

	playbackState := "Connecting"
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
		{Name: "Voice", Value: fmt.Sprintf("<#%s>", sess.channelID), Inline: &inlineTrue},
		{Name: "Host", Value: fmt.Sprintf("<@%s>", sess.ownerUserID), Inline: &inlineTrue},
		{Name: "Spotify Device", Value: st.DeviceName, Inline: &inlineTrue},
		{Name: "State", Value: playbackState, Inline: &inlineTrue},
	}

	if st.Connected {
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
	fields = append(fields, discord.EmbedField{Name: "Your Spotify", Value: linkText, Inline: &inlineTrue})
	if st.LastError != "" {
		fields = append(fields, discord.EmbedField{Name: "Playback Notice", Value: st.LastError})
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
	guildID := e.VoiceState.GuildID
	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok {
		return
	}

	selfID := b.client.ID()
	if selfID == 0 {
		selfID = b.client.ApplicationID
	}

	channelID := sess.channelID
	if e.VoiceState.UserID == selfID {
		if e.VoiceState.ChannelID == nil {
			if popped, exists := b.sessions.PopByGuild(guildID); exists {
				go b.teardownWithLock(popped, "bot disconnected from voice")
			}
			return
		}
		channelID = *e.VoiceState.ChannelID
		b.sessions.UpdateChannel(guildID, channelID)
	}

	if b.countHumanListeners(guildID, channelID, selfID) > 0 {
		return
	}

	if popped, exists := b.sessions.PopByGuild(guildID); exists {
		go b.teardownWithLock(popped, "voice channel empty")
	}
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
	if sess.provider != nil {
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
