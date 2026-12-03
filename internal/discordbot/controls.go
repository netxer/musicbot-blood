package discordbot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/audio"
	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

const (
	ctrlIDPrefix      = "mb:ctrl:"
	ctrlViewStatus    = "status"
	ctrlViewQueue     = "queue"
	ctrlActionPrev    = "prev"
	ctrlActionToggle  = "toggle"
	ctrlActionNext    = "next"
	ctrlActionShuffle = "shuffle"
	ctrlActionRefresh = "refresh"
	ctrlActionVolDown = "voldown"
	ctrlActionVolUp   = "volup"
	ctrlActionLeave   = "leave"

	maxSeekSeconds = 24 * 3600 // 24 hours upper bound against integer overflow

	spotifyControlSyncTimeout      = 2 * time.Second
	spotifyControlSyncPollInterval = 75 * time.Millisecond
	statusMenuVolumeStep           = 10
	statusMenuUpNextPreviewLimit   = 5
)

// parseSeekPosition parses a user-supplied playback position in SS, MM:SS, or HH:MM:SS format
// and returns the position in milliseconds. Negative or malformed inputs are rejected.
func parseSeekPosition(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("position cannot be empty (use seconds like `90`, `MM:SS` like `1:30`, or `HH:MM:SS`)")
	}

	parts := strings.Split(s, ":")
	if len(parts) < 1 || len(parts) > 3 {
		return 0, fmt.Errorf("invalid position %q (use seconds like `90`, `MM:SS` like `1:30`, or `HH:MM:SS`)", raw)
	}

	vals := make([]int64, len(parts))
	for i, part := range parts {
		if part == "" || !isASCIIDigits(part) {
			return 0, fmt.Errorf("invalid position %q (use non-negative numbers like `90`, `1:30`, or `1:02:30`)", raw)
		}
		v, err := strconv.ParseInt(part, 10, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("invalid position %q", raw)
		}
		vals[i] = v
	}

	var totalSec int64
	switch len(vals) {
	case 1:
		totalSec = vals[0]
	case 2:
		if vals[1] >= 60 {
			return 0, fmt.Errorf("seconds must be between 00 and 59 in %q", raw)
		}
		if vals[0] > maxSeekSeconds/60 {
			return 0, fmt.Errorf("position %q is too large", raw)
		}
		totalSec = vals[0]*60 + vals[1]
	case 3:
		if vals[1] >= 60 || vals[2] >= 60 {
			return 0, fmt.Errorf("minutes and seconds must be between 00 and 59 in %q", raw)
		}
		if vals[0] > maxSeekSeconds/3600 {
			return 0, fmt.Errorf("position %q is too large", raw)
		}
		totalSec = vals[0]*3600 + vals[1]*60 + vals[2]
	}

	if totalSec < 0 || totalSec > maxSeekSeconds {
		return 0, fmt.Errorf("position %q is out of range", raw)
	}
	return totalSec * 1000, nil
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func makeControlButtonID(view, action string) string {
	return ctrlIDPrefix + view + ":" + action
}

func parseControlButtonID(customID string) (view, action string, ok bool) {
	if !strings.HasPrefix(customID, ctrlIDPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(customID, ctrlIDPrefix)
	parts := strings.Split(rest, ":")
	if len(parts) != 2 {
		return "", "", false
	}
	view, action = parts[0], parts[1]
	switch view {
	case ctrlViewStatus, ctrlViewQueue:
	default:
		return "", "", false
	}
	switch action {
	case ctrlActionPrev, ctrlActionToggle, ctrlActionNext, ctrlActionShuffle, ctrlActionRefresh:
		return view, action, true
	case ctrlActionVolDown, ctrlActionVolUp, ctrlActionLeave:
		if view == ctrlViewStatus {
			return view, action, true
		}
		return "", "", false
	default:
		return "", "", false
	}
}

func buildPauseResumeButton(view string, paused bool) discord.ButtonComponent {
	id := makeControlButtonID(view, ctrlActionToggle)
	if paused {
		return discord.NewSuccessButton("Resume", id)
	}
	return discord.NewPrimaryButton("Pause", id)
}

func buildStatusControlRow(paused bool) discord.ActionRowComponent {
	return discord.NewActionRow(
		discord.NewSecondaryButton("Previous", makeControlButtonID(ctrlViewStatus, ctrlActionPrev)),
		buildPauseResumeButton(ctrlViewStatus, paused),
		discord.NewSecondaryButton("Next", makeControlButtonID(ctrlViewStatus, ctrlActionNext)),
		discord.NewSecondaryButton("Refresh", makeControlButtonID(ctrlViewStatus, ctrlActionRefresh)),
	)
}

func buildStatusMenuActionRow(inviteURL string) discord.ActionRowComponent {
	buttons := []discord.InteractiveComponent{
		discord.NewSecondaryButton("Vol -", makeControlButtonID(ctrlViewStatus, ctrlActionVolDown)),
		discord.NewSecondaryButton("Vol +", makeControlButtonID(ctrlViewStatus, ctrlActionVolUp)),
		discord.NewSecondaryButton("Shuffle", makeControlButtonID(ctrlViewStatus, ctrlActionShuffle)),
		discord.NewDangerButton("Leave", makeControlButtonID(ctrlViewStatus, ctrlActionLeave)),
	}
	if inviteURL != "" {
		buttons = append(buttons, discord.NewLinkButton("Invite Bot", inviteURL))
	}
	return discord.NewActionRow(buttons...)
}

func buildQueueControlRow(paused bool) discord.ActionRowComponent {
	return discord.NewActionRow(
		discord.NewSecondaryButton("Previous", makeControlButtonID(ctrlViewQueue, ctrlActionPrev)),
		buildPauseResumeButton(ctrlViewQueue, paused),
		discord.NewSecondaryButton("Next", makeControlButtonID(ctrlViewQueue, ctrlActionNext)),
		discord.NewSecondaryButton("Shuffle", makeControlButtonID(ctrlViewQueue, ctrlActionShuffle)),
		discord.NewSecondaryButton("Refresh", makeControlButtonID(ctrlViewQueue, ctrlActionRefresh)),
	)
}

func (b *Bot) onComponentInteraction(e *events.ComponentInteractionCreate) {
	if e == nil || e.Data.Type() != discord.ComponentTypeButton {
		return
	}
	view, action, ok := parseControlButtonID(e.ButtonInteractionData().CustomID())
	if !ok {
		return
	}

	guildIDPtr := e.GuildID()
	if guildIDPtr == nil {
		b.replyComponentEphemeral(e, "This bot can only be used inside a server.")
		return
	}
	guildID := *guildIDPtr
	if !b.access.IsGuildAllowed(guildID) {
		b.replyComponentEphemeral(e, "This bot is not enabled for this server.")
		return
	}

	var roleIDs []snowflake.ID
	if member := e.Member(); member != nil {
		roleIDs = member.RoleIDs
	}
	userID := e.User().ID
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyComponentEphemeral(e, "You are not authorized to control this bot.")
		return
	}

	go b.handleControlButton(e, guildID, userID, view, action)
}

func (b *Bot) handleControlButton(
	e *events.ComponentInteractionCreate,
	guildID, userID snowflake.ID,
	view, action string,
) {
	if err := e.DeferUpdateMessage(); err != nil {
		b.log.Warn("failed to defer component interaction", slog.String("view", view), slog.String("action", action), slog.Any("err", err))
		return
	}

	var actionErr error
	if action != ctrlActionRefresh {
		sess, hasSess := b.sessions.GetByGuild(guildID)
		if !hasSess {
			actionErr = fmt.Errorf("I'm not connected to a voice channel in this server. Run `/join` first")
		} else {
			timeout := spotifyCallTimeout
			if action == ctrlActionNext || action == ctrlActionPrev {
				timeout = spotifyResumeTimeout
			}
			actCtx, actCancel := context.WithTimeout(context.Background(), timeout)
			before := captureSpotifyControlSnapshot(actCtx, sess, action)
			actionErr = b.executeControlAction(actCtx, sess, action)
			actCancel()
			if actionErr == nil && before.valid && (sess.queue == nil || !sess.queue.IsPlayingExternal()) {
				waitCtx, waitCancel := context.WithTimeout(context.Background(), spotifyControlSyncTimeout)
				waitForSpotifyControlSync(waitCtx, sess.spSession, action, before, spotifyControlSyncPollInterval)
				waitCancel()
			}
		}
	}

	renderCtx, renderCancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
	defer renderCancel()

	var (
		embed      discord.Embed
		components []discord.LayoutComponent
		renderErr  error
	)
	switch view {
	case ctrlViewStatus:
		embed, components, renderErr = b.buildStatusMessage(renderCtx, guildID, userID)
	case ctrlViewQueue:
		embed, components, renderErr = b.buildQueueMessage(renderCtx, guildID)
	}

	if view == ctrlViewStatus && e.Message.ID != 0 && e.Message.ChannelID != 0 {
		b.setStatusMenu(guildID, e.Message.ChannelID, e.Message.ID, userID)
	}

	if renderErr != nil {
		if actionErr == nil {
			actionErr = renderErr
		}
	} else {
		if components == nil {
			components = []discord.LayoutComponent{}
		}
		if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
			Embeds:     &[]discord.Embed{embed},
			Components: &components,
		}); err != nil {
			b.log.Warn("failed to update interactive control message", slog.String("view", view), slog.Any("err", err))
		}
		if view == ctrlViewQueue && action != ctrlActionRefresh && actionErr == nil {
			b.refreshStatusMenuAsync(guildID)
		}
	}

	if actionErr != nil {
		if _, err := b.client.Rest.CreateFollowupMessage(b.client.ApplicationID, e.Token(), discord.MessageCreate{
			Content: formatUserPlaybackError(actionErr),
			Flags:   discord.MessageFlagEphemeral,
		}); err != nil {
			b.log.Warn("failed to send ephemeral control error follow-up", slog.String("action", action), slog.Any("err", err))
		}
	}
}

func (b *Bot) executeControlAction(ctx context.Context, sess guildSession, action string) error {
	switch action {
	case ctrlActionPrev:
		if sess.queue != nil {
			_, err := sess.queue.Previous(ctx)
			return err
		}
		if sess.audioOnly || sess.spSession == nil {
			return fmt.Errorf("no previous track available")
		}
		return sess.spSession.Previous(ctx)

	case ctrlActionNext:
		if sess.queue != nil {
			_, err := sess.queue.Skip(ctx)
			return err
		}
		if sess.audioOnly || sess.spSession == nil {
			return fmt.Errorf("nothing is currently playing and the queue is empty")
		}
		return sess.spSession.Next(ctx)

	case ctrlActionToggle:
		paused := isSessionPaused(ctx, sess)
		if sess.queue != nil {
			if paused {
				_, err := sess.queue.Resume(ctx)
				return err
			}
			_, err := sess.queue.Pause(ctx)
			return err
		}
		if sess.audioOnly || sess.spSession == nil {
			return fmt.Errorf("nothing is currently playing")
		}
		if paused {
			return sess.spSession.Resume(ctx)
		}
		return sess.spSession.Pause(ctx)

	case ctrlActionShuffle:
		if sess.queue == nil {
			return fmt.Errorf("queue storage is unavailable on this session")
		}
		n, err := sess.queue.Shuffle(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("the queue is empty — nothing to shuffle")
		}
		if n == 1 {
			return fmt.Errorf("need at least 2 songs in the queue to shuffle")
		}
		return nil

	case ctrlActionVolDown:
		return b.adjustSessionVolume(ctx, sess, -statusMenuVolumeStep)

	case ctrlActionVolUp:
		return b.adjustSessionVolume(ctx, sess, statusMenuVolumeStep)

	case ctrlActionLeave:
		b.leaveGuildSession(sess.guildID, "user clicked Leave in main menu")
		return nil

	case ctrlActionRefresh:
		return nil

	default:
		return fmt.Errorf("unknown control action %q", action)
	}
}

func (b *Bot) adjustSessionVolume(ctx context.Context, sess guildSession, delta int) error {
	cur := b.cfg.SpotifyInitialVolume
	if sess.queue != nil {
		if ext := sess.queue.ExternalStatus(); ext != nil {
			cur = ext.Volume
		} else if sess.spSession != nil {
			if st, err := sess.spSession.Status(ctx); err == nil && st != nil {
				cur = volumePercentFromStatus(st, cur)
			}
		}
	} else if sess.spSession != nil {
		if st, err := sess.spSession.Status(ctx); err == nil && st != nil {
			cur = volumePercentFromStatus(st, cur)
		}
	}

	next := cur + delta
	if next < 0 {
		next = 0
	} else if next > 100 {
		next = 100
	}

	if sess.queue != nil {
		sess.queue.SetVolume(next)
	}
	if sess.spSession != nil {
		if err := sess.spSession.SetVolume(ctx, next); err != nil {
			if sess.queue != nil && sess.queue.IsPlayingExternal() {
				return nil
			}
			return err
		}
		b.persistSessionSnapshot(sess.guildID, sess.spSession, next)
	}
	return nil
}

func isSessionPaused(ctx context.Context, sess guildSession) bool {
	if sess.queue != nil {
		if ext := sess.queue.ExternalStatus(); ext != nil {
			return ext.Paused
		}
	}
	if sess.audioOnly || sess.spSession == nil {
		return false
	}
	st, err := sess.spSession.Status(ctx)
	if err != nil || st == nil || st.Stopped || st.Track == nil {
		return false
	}
	return st.Paused
}

type spotifyControlSnapshot struct {
	valid    bool
	trackURI string
	posMs    int64
	paused   bool
	stopped  bool
}

func captureSpotifyControlSnapshot(ctx context.Context, sess guildSession, action string) spotifyControlSnapshot {
	switch action {
	case ctrlActionNext, ctrlActionPrev, ctrlActionToggle:
	default:
		return spotifyControlSnapshot{}
	}
	if sess.audioOnly || isAudioOnlySession(sess.spSession) || sess.spSession == nil {
		return spotifyControlSnapshot{}
	}
	if sess.queue != nil && sess.queue.IsPlayingExternal() {
		return spotifyControlSnapshot{}
	}
	st, err := sess.spSession.Status(ctx)
	if err != nil || st == nil {
		return spotifyControlSnapshot{}
	}
	snap := spotifyControlSnapshot{
		valid:   true,
		paused:  st.Paused,
		stopped: st.Stopped || st.Track == nil,
	}
	if st.Track != nil {
		snap.trackURI = st.Track.URI
		snap.posMs = st.Track.PositionMs
	}
	return snap
}

func spotifyControlStateChanged(action string, before spotifyControlSnapshot, st *spotify.Status) bool {
	if st == nil {
		return false
	}
	curStopped := st.Stopped || st.Track == nil
	var (
		curURI string
		curPos int64
	)
	if st.Track != nil {
		curURI = st.Track.URI
		curPos = st.Track.PositionMs
	}
	switch action {
	case ctrlActionNext:
		if before.stopped {
			return !curStopped
		}
		return curStopped || curURI != before.trackURI
	case ctrlActionPrev:
		if before.stopped {
			return !curStopped
		}
		return curStopped || curURI != before.trackURI || (before.posMs > 3000 && curPos < 2000)
	case ctrlActionToggle:
		return curStopped != before.stopped || st.Paused != before.paused
	default:
		return true
	}
}

func waitForSpotifyControlSync(
	ctx context.Context,
	spSess spotify.Session,
	action string,
	before spotifyControlSnapshot,
	pollInterval time.Duration,
) {
	if !before.valid || spSess == nil {
		return
	}
	if pollInterval <= 0 {
		pollInterval = spotifyControlSyncPollInterval
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		st, err := spSess.Status(ctx)
		if err == nil && spotifyControlStateChanged(action, before, st) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (b *Bot) buildStatusMessage(ctx context.Context, guildID, userID snowflake.ID) (discord.Embed, []discord.LayoutComponent, error) {
	inlineTrue := true
	linkText := "Not linked (optional — run `/link` for Spotify)"
	if b.spotify != nil {
		linkSt, linkErr := b.spotify.LinkStatus(userID.String())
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
	}

	ytLinkText := b.youtubeLinkStatusText(ctx, userID)

	var inviteURL string
	if b.cfg == nil || len(b.cfg.GuildIDs) == 0 {
		inviteURL = b.InviteURL()
	}

	sess, hasSess := b.sessions.GetByGuild(guildID)
	if !hasSess {
		idleFields := []discord.EmbedField{
			{Name: "Server Session", Value: "Idle — run `/join` or `/rejoin` in a voice channel", Inline: &inlineTrue},
			{Name: "Your Spotify", Value: linkText, Inline: &inlineTrue},
			{Name: "Your YouTube", Value: ytLinkText, Inline: &inlineTrue},
		}
		if lpStore, ok := b.store.(LastPlaybackStore); ok && lpStore != nil {
			if last, lpErr := lpStore.GetLastPlayback(ctx, guildID.String()); lpErr == nil && last != nil && last.HasTrack() {
				idleFields = append(idleFields, discord.EmbedField{
					Name:  "Last Played (24h)",
					Value: fmt.Sprintf("%s · Run `/rejoin` to resume", formatLastPlaybackDisplay(last)),
				})
			}
		}
		embed := discord.Embed{
			Title:  "Music Bot — Main Menu",
			Color:  spotifyGreenColor,
			Fields: idleFields,
		}
		var components []discord.LayoutComponent
		if inviteURL != "" {
			components = []discord.LayoutComponent{
				discord.NewActionRow(discord.NewLinkButton("Invite Bot", inviteURL)),
			}
		}
		return embed, components, nil
	}

	var extNP *ExternalNowPlaying
	if sess.queue != nil {
		extNP = sess.queue.ExternalStatus()
	}

	var (
		st  *spotify.Status
		err error
	)
	if sess.spSession != nil {
		st, err = sess.spSession.Status(ctx)
		if err != nil && extNP == nil {
			return discord.Embed{}, nil, fmt.Errorf("failed to query playback status: %w", err)
		}
	}

	isAudioOnly := sess.audioOnly || isAudioOnlySession(sess.spSession)
	isPaused := false
	playbackState := "Connecting"
	if extNP != nil {
		isPaused = extNP.Paused
		if extNP.Paused {
			playbackState = "Paused (" + media.Source(extNP.Item.Source).Label() + ")"
		} else {
			playbackState = "Playing (" + media.Source(extNP.Item.Source).Label() + ")"
		}
	} else if isAudioOnly {
		playbackState = "Idle (YouTube / SoundCloud Mode)"
	} else if st != nil && st.Connected {
		switch {
		case st.Stopped || st.Track == nil:
			playbackState = "Idle / Stopped"
		case st.Paused:
			playbackState = "Paused (Spotify)"
			isPaused = true
		case st.Buffering:
			playbackState = "Buffering"
		default:
			playbackState = "Playing (Spotify)"
		}
	}

	deviceName := b.cfg.SpotifyDeviceName
	if st != nil && st.DeviceName != "" {
		deviceName = st.DeviceName
	} else if isAudioOnly {
		deviceName = "YouTube / SoundCloud Mode"
	}

	deviceFieldName := "Spotify Device"
	if isAudioOnly {
		deviceFieldName = "Playback Mode"
	}

	fields := []discord.EmbedField{
		{Name: "Voice", Value: fmt.Sprintf("<#%s>", sess.channelID), Inline: &inlineTrue},
		{Name: "Host", Value: fmt.Sprintf("<@%s>", sess.ownerUserID), Inline: &inlineTrue},
		{Name: deviceFieldName, Value: deviceName, Inline: &inlineTrue},
		{Name: "State", Value: playbackState, Inline: &inlineTrue},
	}

	if extNP != nil {
		fields = append(fields, discord.EmbedField{
			Name:   "Volume",
			Value:  fmt.Sprintf("%d%%", extNP.Volume),
			Inline: &inlineTrue,
		})
	} else if st != nil && (st.Connected || isAudioOnly) {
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
	var upcoming []state.QueueItem
	if qs, ok := b.store.(QueueStore); ok && qs != nil {
		if items, qErr := qs.ListQueue(ctx, guildID.String()); qErr == nil && len(items) > 0 {
			upcoming = items
			fields = append(fields, discord.EmbedField{
				Name:   "Queue",
				Value:  fmt.Sprintf("%d song(s) (`/queue`)", len(items)),
				Inline: &inlineTrue,
			})
		}
	}
	fields = append(fields,
		discord.EmbedField{Name: "Your Spotify", Value: linkText, Inline: &inlineTrue},
		discord.EmbedField{Name: "Your YouTube", Value: ytLinkText, Inline: &inlineTrue},
	)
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
	if len(upcoming) > 0 {
		fields = append(fields, discord.EmbedField{
			Name:  fmt.Sprintf("Up Next (%d)", len(upcoming)),
			Value: formatStatusUpNextPreview(upcoming),
		})
	}
	if st != nil && st.LastError != "" && extNP == nil && !isAudioOnly {
		fields = append(fields, discord.EmbedField{Name: "Playback Notice", Value: st.LastError})
	}

	embed := discord.Embed{
		Title:  "Music Bot — Main Menu",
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
		stateSuffix := ""
		if extNP.Paused {
			stateSuffix = " · Paused"
		}
		embed.Description = fmt.Sprintf("**%s** — %s\n*Source:* %s%s (`%s`)",
			extNP.Item.Title,
			artist,
			media.Source(extNP.Item.Source).Label(),
			stateSuffix,
			durStr,
		)
		if extNP.Item.ThumbnailURL != "" {
			embed.Thumbnail = &discord.EmbedResource{URL: extNP.Item.ThumbnailURL}
		}
	} else if !isAudioOnly && st != nil && st.Track != nil {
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

	components := []discord.LayoutComponent{
		buildStatusControlRow(isPaused),
		buildStatusMenuActionRow(inviteURL),
	}
	return embed, components, nil
}

func formatStatusUpNextPreview(upcoming []state.QueueItem) string {
	var sb strings.Builder
	limit := min(len(upcoming), statusMenuUpNextPreviewLimit)
	for i := 0; i < limit; i++ {
		item := upcoming[i]
		srcLabel := media.Source(item.Source).Label()
		line := fmt.Sprintf("%d. `[%s]` %s\n", i+1, srcLabel, formatQueueItemDisplay(&item))
		if sb.Len()+len(line) > 950 {
			limit = i
			break
		}
		sb.WriteString(line)
	}
	if remaining := len(upcoming) - limit; remaining > 0 {
		sb.WriteString(fmt.Sprintf("*…and %d more (`/queue`)*", remaining))
	}
	return strings.TrimSpace(sb.String())
}

func formatLastPlaybackDisplay(last *state.LastPlayback) string {
	if last == nil {
		return "track"
	}
	if last.ExtURL != "" {
		title := strings.TrimSpace(last.ExtTitle)
		if title == "" {
			title = last.ExtURL
		}
		src := media.Source(last.ExtSource).Label()
		pos := ""
		if last.ExtPositionMs > 0 {
			pos = fmt.Sprintf(" at `%s`", formatDurationMs(last.ExtPositionMs))
		}
		if artist := strings.TrimSpace(last.ExtArtist); artist != "" {
			return fmt.Sprintf("**%s** — %s (%s%s)", title, artist, src, pos)
		}
		return fmt.Sprintf("**%s** (%s%s)", title, src, pos)
	}
	title := strings.TrimSpace(last.TrackTitle)
	if title == "" {
		title = last.TrackURI
		if title == "" {
			title = last.ContextURI
		}
	}
	pos := ""
	if last.PositionMs > 0 {
		pos = fmt.Sprintf(" at `%s`", formatDurationMs(last.PositionMs))
	}
	if artist := strings.TrimSpace(last.TrackArtist); artist != "" {
		return fmt.Sprintf("**%s** — %s (Spotify%s)", title, artist, pos)
	}
	return fmt.Sprintf("**%s** (Spotify%s)", title, pos)
}

func (b *Bot) setStatusMenu(guildID, channelID, messageID, userID snowflake.ID) {
	if guildID == 0 || channelID == 0 || messageID == 0 {
		return
	}
	b.statusMenuMu.Lock()
	if b.statusMenus == nil {
		b.statusMenus = make(map[snowflake.ID]statusMenuRef)
	}
	b.statusMenus[guildID] = statusMenuRef{
		channelID: channelID,
		messageID: messageID,
		userID:    userID,
	}
	b.statusMenuMu.Unlock()
}

func (b *Bot) refreshStatusMenuAsync(guildID snowflake.ID) {
	if guildID == 0 || b.shuttingDown.Load() {
		return
	}
	b.statusMenuMu.Lock()
	_, ok := b.statusMenus[guildID]
	b.statusMenuMu.Unlock()
	if !ok {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), spotifyCallTimeout)
		defer cancel()
		b.refreshStatusMenu(ctx, guildID)
	}()
}

func (b *Bot) refreshStatusMenu(ctx context.Context, guildID snowflake.ID) {
	b.statusMenuMu.Lock()
	ref, ok := b.statusMenus[guildID]
	b.statusMenuMu.Unlock()
	if !ok || ref.channelID == 0 || ref.messageID == 0 {
		return
	}

	embed, components, err := b.buildStatusMessage(ctx, guildID, ref.userID)
	if err != nil {
		if b.log != nil {
			b.log.Debug("failed building status menu update", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
		return
	}
	if components == nil {
		components = []discord.LayoutComponent{}
	}
	update := discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &components,
	}

	if b.statusMenuUpdater != nil {
		if err := b.statusMenuUpdater(ref.channelID, ref.messageID, update); err != nil && b.log != nil {
			b.log.Debug("failed updating live status menu via updater", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
		return
	}
	if b.client == nil || b.client.Rest == nil {
		return
	}
	if _, err := b.client.Rest.UpdateMessage(ref.channelID, ref.messageID, update); err != nil {
		if b.log != nil {
			b.log.Debug("failed updating live status menu message", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
		// Forget deleted/inaccessible menu messages so we stop retrying them.
		if strings.Contains(err.Error(), "10008") || strings.Contains(strings.ToLower(err.Error()), "unknown message") {
			b.statusMenuMu.Lock()
			if cur, exists := b.statusMenus[guildID]; exists && cur.messageID == ref.messageID {
				delete(b.statusMenus, guildID)
			}
			b.statusMenuMu.Unlock()
		}
	}
}

func (b *Bot) buildQueueMessage(ctx context.Context, guildID snowflake.ID) (discord.Embed, []discord.LayoutComponent, error) {
	sess, hasSess := b.sessions.GetByGuild(guildID)
	if !hasSess {
		embed := discord.Embed{
			Title:       "Playback Queue",
			Description: "I'm not connected to a voice channel in this server. Run `/join` first.",
			Color:       spotifyGreenColor,
		}
		return embed, nil, nil
	}
	if sess.queue == nil {
		return discord.Embed{}, nil, fmt.Errorf("queue tracking is unavailable on this session")
	}

	view, err := sess.queue.View(ctx)
	if err != nil {
		return discord.Embed{}, nil, fmt.Errorf("could not load queue: %w", err)
	}

	isAudioOnly := sess.audioOnly || isAudioOnlySession(sess.spSession)
	isPaused := false

	var desc strings.Builder
	if view.ExternalPlaying != nil {
		srcLabel := media.Source(view.ExternalPlaying.Item.Source).Label()
		if view.ExternalPlaying.Paused {
			srcLabel += " · Paused"
			isPaused = true
		}
		durText := formatDurationMs(view.ExternalPlaying.PositionMs)
		if view.ExternalPlaying.Item.DurationMs > 0 {
			durText += " / " + formatDurationMs(view.ExternalPlaying.Item.DurationMs)
		}
		desc.WriteString(fmt.Sprintf("**Now Playing [%s]:** %s (`%s`)\n\n",
			srcLabel,
			formatItemTitle(&view.ExternalPlaying.Item),
			durText,
		))
	} else if !isAudioOnly && sess.spSession != nil {
		if st, stErr := sess.spSession.Status(ctx); stErr == nil && st != nil && !st.Stopped && st.Track != nil {
			artists := strings.Join(st.Track.Artists, ", ")
			titleLine := fmt.Sprintf("**%s**", st.Track.Name)
			if artists != "" {
				titleLine += " — " + artists
			}
			stateTag := "Spotify"
			if st.Paused {
				stateTag = "Spotify · Paused"
				isPaused = true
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
	} else {
		desc.WriteString("**Now Playing:** Idle (YouTube / SoundCloud Mode)\n\n")
	}

	if len(view.Upcoming) == 0 {
		if isAudioOnly {
			desc.WriteString("*The queue is currently empty.* Use `/que` to add YouTube or SoundCloud songs and playlists.")
		} else {
			desc.WriteString("*The queue is currently empty.* Use `/que` to add Spotify, YouTube, or SoundCloud songs.")
		}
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

	if view.WillResumeSpot && !isAudioOnly {
		desc.WriteString("\n*Spotify playback will resume automatically after the queue finishes.*")
	}

	embed := discord.Embed{
		Title:       "Playback Queue",
		Description: strings.TrimSpace(desc.String()),
		Color:       spotifyGreenColor,
	}
	components := []discord.LayoutComponent{buildQueueControlRow(isPaused)}
	return embed, components, nil
}

func (b *Bot) replyComponentEphemeral(e *events.ComponentInteractionCreate, msg string) {
	if err := e.CreateMessage(discord.MessageCreate{
		Content: msg,
		Flags:   discord.MessageFlagEphemeral,
	}); err != nil {
		b.log.Warn("failed to send ephemeral component reply", slog.Any("err", err))
	}
}

func formatUserPlaybackError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, spotify.ErrAuthExpired):
		return "Your Spotify login expired or was revoked. Run `/unlink` and then `/link` to reconnect."
	case errors.Is(err, spotify.ErrPremiumRequired):
		return "Spotify Premium is required to control Spotify playback."
	case errors.Is(err, spotify.ErrNotLinked):
		return "Spotify is not linked for this session. Run `/link` and `/join force:true` for Spotify Connect, or queue YouTube/SoundCloud tracks with `/que`."
	default:
		return err.Error()
	}
}
