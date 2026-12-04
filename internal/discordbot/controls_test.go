package discordbot

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/config"
	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

func TestParseSeekPosition(t *testing.T) {
	valid := []struct {
		raw  string
		want int64
	}{
		{"0", 0},
		{"45", 45_000},
		{"90", 90_000},
		{"  125  ", 125_000},
		{"0:00", 0},
		{"0:05", 5_000},
		{"1:30", 90_000},
		{"12:05", 725_000},
		{"0:00:00", 0},
		{"1:02:03", 3_723_000},
		{"2:30:45", 9_045_000},
	}
	for _, tc := range valid {
		got, err := parseSeekPosition(tc.raw)
		if err != nil {
			t.Fatalf("parseSeekPosition(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("parseSeekPosition(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"-10",
		"+10",
		"-1:30",
		"1:-30",
		"1:60",
		"1:60:00",
		"1:00:60",
		"1:2:3:4",
		"abc",
		"1:",
		":30",
		"1.5",
		"1 : 30",
		"999999",
		"25:00:00",
	}
	for _, raw := range invalid {
		if got, err := parseSeekPosition(raw); err == nil {
			t.Fatalf("parseSeekPosition(%q) = %d, want error", raw, got)
		}
	}
}

func TestControlButtonIDRoutingAndPauseResumeRendering(t *testing.T) {
	validCases := []struct {
		id     string
		view   string
		action string
	}{
		{"mb:ctrl:status:prev", ctrlViewStatus, ctrlActionPrev},
		{"mb:ctrl:status:toggle", ctrlViewStatus, ctrlActionToggle},
		{"mb:ctrl:status:next", ctrlViewStatus, ctrlActionNext},
		{"mb:ctrl:status:shuffle", ctrlViewStatus, ctrlActionShuffle},
		{"mb:ctrl:status:refresh", ctrlViewStatus, ctrlActionRefresh},
		{"mb:ctrl:status:voldown", ctrlViewStatus, ctrlActionVolDown},
		{"mb:ctrl:status:volup", ctrlViewStatus, ctrlActionVolUp},
		{"mb:ctrl:status:leave", ctrlViewStatus, ctrlActionLeave},
		{"mb:ctrl:queue:prev", ctrlViewQueue, ctrlActionPrev},
		{"mb:ctrl:queue:toggle", ctrlViewQueue, ctrlActionToggle},
		{"mb:ctrl:queue:next", ctrlViewQueue, ctrlActionNext},
		{"mb:ctrl:queue:shuffle", ctrlViewQueue, ctrlActionShuffle},
		{"mb:ctrl:queue:refresh", ctrlViewQueue, ctrlActionRefresh},
	}
	for _, tc := range validCases {
		v, a, ok := parseControlButtonID(tc.id)
		if !ok || v != tc.view || a != tc.action {
			t.Fatalf("parseControlButtonID(%q) = (%q, %q, %v), want (%q, %q, true)", tc.id, v, a, ok, tc.view, tc.action)
		}
	}

	invalidIDs := []string{
		"",
		"other:ctrl:status:prev",
		"mb:ctrl:queue:voldown", // volume & leave are main-menu (status) only
		"mb:ctrl:queue:leave",
		"mb:ctrl:status:unknown",
		"mb:ctrl:unknown:prev",
		"mb:ctrl:status",
		"mb:ctrl:status:prev:extra",
	}
	for _, id := range invalidIDs {
		if v, a, ok := parseControlButtonID(id); ok {
			t.Fatalf("parseControlButtonID(%q) = (%q, %q, true), want false", id, v, a)
		}
	}

	// Verify /status row buttons reflect live playing vs paused state.
	statusPlaying := buildStatusControlRow(false)
	if len(statusPlaying.Components) != 4 {
		t.Fatalf("status row button count = %d, want 4", len(statusPlaying.Components))
	}
	togglePlaying := statusPlaying.Components[1].(discord.ButtonComponent)
	if togglePlaying.Label != "Pause" || togglePlaying.Style != discord.ButtonStylePrimary || togglePlaying.CustomID != "mb:ctrl:status:toggle" {
		t.Fatalf("status playing toggle button = %+v", togglePlaying)
	}
	nextStatusBtn := statusPlaying.Components[2].(discord.ButtonComponent)
	if nextStatusBtn.Label != "Next" || nextStatusBtn.CustomID != "mb:ctrl:status:next" {
		t.Fatalf("status next button = %+v, want label Next", nextStatusBtn)
	}

	statusPaused := buildStatusControlRow(true)
	togglePaused := statusPaused.Components[1].(discord.ButtonComponent)
	if togglePaused.Label != "Resume" || togglePaused.Style != discord.ButtonStyleSuccess || togglePaused.CustomID != "mb:ctrl:status:toggle" {
		t.Fatalf("status paused toggle button = %+v", togglePaused)
	}

	// Verify /queue row has 5 buttons including Next & Shuffle and reflects paused state.
	queuePaused := buildQueueControlRow(true)
	if len(queuePaused.Components) != 5 {
		t.Fatalf("queue row button count = %d, want 5", len(queuePaused.Components))
	}
	qToggle := queuePaused.Components[1].(discord.ButtonComponent)
	qNext := queuePaused.Components[2].(discord.ButtonComponent)
	qShuffle := queuePaused.Components[3].(discord.ButtonComponent)
	if qToggle.Label != "Resume" || qToggle.CustomID != "mb:ctrl:queue:toggle" {
		t.Fatalf("queue paused toggle button = %+v", qToggle)
	}
	if qNext.Label != "Next" || qNext.CustomID != "mb:ctrl:queue:next" {
		t.Fatalf("queue next button = %+v, want label Next", qNext)
	}
	if qShuffle.Label != "Shuffle" || qShuffle.CustomID != "mb:ctrl:queue:shuffle" {
		t.Fatalf("queue shuffle button = %+v", qShuffle)
	}
}

func TestBuildStatusAndQueueMessages_WithLiveButtonsAndControlExecution(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "ui.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	guildID := snowflake.ID(5001)
	chanID := snowflake.ID(5002)
	userID := snowflake.ID(5003)

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{
			status: &spotify.Status{
				Connected:   false,
				Stopped:     true,
				DeviceName:  "SoundCloud Mode",
				Volume:      75,
				VolumeSteps: 100,
			},
		},
		sinkName:  "mb_ui",
		audioOnly: true,
	}
	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/artist/ui1": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/artist/ui1",
				Title:      "UI Song 1",
				Artist:     "Artist 1",
				DurationMs: 180000,
			},
			"https://soundcloud.com/artist/ui2": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/artist/ui2",
				Title:      "UI Song 2",
				Artist:     "Artist 2",
				DurationMs: 150000,
			},
			"https://soundcloud.com/artist/ui3": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/artist/ui3",
				Title:      "UI Song 3",
				Artist:     "Artist 3",
				DurationMs: 140000,
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator(guildID.String(), 75, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	b := &Bot{
		cfg:      &config.Config{SpotifyDeviceName: "Discord Music Bot", SpotifyInitialVolume: 80},
		access:   NewAccessControl(nil, nil, nil),
		spotify:  &fakeSpotifyManager{},
		store:    st,
		log:      slog.New(slog.DiscardHandler),
		sessions: newSessionRegistry(),
	}

	ctx := context.Background()

	// Idle guild -> /status has no playback buttons.
	idleEmbed, idleComps, err := b.buildStatusMessage(ctx, guildID, userID)
	if err != nil {
		t.Fatalf("buildStatusMessage (idle): %v", err)
	}
	if len(idleComps) != 0 || idleEmbed.Title != "Music Bot — Main Menu" {
		t.Fatalf("expected idle status with 0 components, got comps=%d title=%q", len(idleComps), idleEmbed.Title)
	}

	// Register active audio-only guild session & enqueue 3 tracks.
	sess := guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		audioOnly:   true,
		spSession:   sp,
		queue:       qc,
	}
	b.sessions.Set(sess)

	_, _ = qc.Enqueue(ctx, "https://soundcloud.com/artist/ui1", userID.String(), false)
	_, _ = qc.Enqueue(ctx, "https://soundcloud.com/artist/ui2", userID.String(), false)
	_, _ = qc.Enqueue(ctx, "https://soundcloud.com/artist/ui3", userID.String(), false)

	// Playing state -> Main Menu has 2 action rows (playback + volume/shuffle/leave) and Up Next preview.
	statusEmbed, statusComps, err := b.buildStatusMessage(ctx, guildID, userID)
	if err != nil || len(statusComps) != 2 {
		t.Fatalf("buildStatusMessage (playing): err=%v comps=%d", err, len(statusComps))
	}
	if !strings.Contains(statusEmbed.Description, "UI Song 1") {
		t.Fatalf("status description missing track: %q", statusEmbed.Description)
	}
	hasUpNext := false
	for _, f := range statusEmbed.Fields {
		if strings.HasPrefix(f.Name, "Up Next") && strings.Contains(f.Value, "UI Song 2") {
			hasUpNext = true
			break
		}
	}
	if !hasUpNext {
		t.Fatalf("expected Main Menu embed to include Up Next preview with UI Song 2, fields=%+v", statusEmbed.Fields)
	}
	row := statusComps[0].(discord.ActionRowComponent)
	if btn := row.Components[1].(discord.ButtonComponent); btn.Label != "Pause" {
		t.Fatalf("expected Pause button while playing, got %q", btn.Label)
	}

	// Click toggle -> pauses playback -> button flips to Resume!
	if err := b.executeControlAction(ctx, sess, ctrlActionToggle); err != nil {
		t.Fatalf("executeControlAction(toggle -> pause): %v", err)
	}
	qEmbed, qComps, err := b.buildQueueMessage(ctx, guildID)
	if err != nil || len(qComps) != 1 {
		t.Fatalf("buildQueueMessage (paused): err=%v comps=%d", err, len(qComps))
	}
	if !strings.Contains(qEmbed.Description, "Paused") {
		t.Fatalf("queue embed missing Paused indicator: %q", qEmbed.Description)
	}
	qRow := qComps[0].(discord.ActionRowComponent)
	if btn := qRow.Components[1].(discord.ButtonComponent); btn.Label != "Resume" {
		t.Fatalf("expected Resume button while paused, got %q", btn.Label)
	}

	// Click toggle again -> resumes playback -> button flips back to Pause!
	if err := b.executeControlAction(ctx, sess, ctrlActionToggle); err != nil {
		t.Fatalf("executeControlAction(toggle -> resume): %v", err)
	}
	if isSessionPaused(ctx, sess) {
		t.Fatal("expected session to be playing after second toggle")
	}

	// Click shuffle on 2 upcoming songs -> succeeds!
	if err := b.executeControlAction(ctx, sess, ctrlActionShuffle); err != nil {
		t.Fatalf("executeControlAction(shuffle): %v", err)
	}

	// Click next -> advances to next queued song!
	if err := b.executeControlAction(ctx, sess, ctrlActionNext); err != nil {
		t.Fatalf("executeControlAction(next): %v", err)
	}
	if ext := qc.ExternalStatus(); ext == nil || ext.Item.Title == "UI Song 1" {
		t.Fatalf("expected Skip control action to advance past UI Song 1, got %+v", ext)
	}
}

func TestSlashCommands_All22CommandsRegistered(t *testing.T) {
	cmds := slashCommands()
	if len(cmds) != 22 {
		t.Fatalf("len(slashCommands()) = %d, want 22", len(cmds))
	}
	want := map[string]bool{
		"link": true, "unlink": true,
		"join": true, "rejoin": true, "leave": true,
		"que": true, "queue": true, "history": true, "remove": true, "move": true,
		"shuffle": true, "clear": true, "pause": true, "resume": true,
		"seek": true, "next": true, "previous": true, "volume": true,
		"quality": true, "status": true, "benchmarks": true, "invite": true,
	}
	got := make(map[string]discord.SlashCommandCreate, len(cmds))
	for _, c := range cmds {
		sc, ok := c.(discord.SlashCommandCreate)
		if !ok {
			t.Fatalf("unexpected non-slash command type: %T", c)
		}
		got[sc.Name] = sc
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Fatalf("missing required slash command /%s", name)
		}
	}

	// Verify /que has song + play_next options.
	queOpts := map[string]bool{}
	for _, opt := range got["que"].Options {
		queOpts[opt.OptionName()] = true
	}
	if !queOpts["song"] || !queOpts["play_next"] {
		t.Fatalf("/que options = %v, want song and play_next", queOpts)
	}

	// Verify /history has optional query and limit (1-25) options.
	histOpts := map[string]discord.ApplicationCommandOption{}
	for _, opt := range got["history"].Options {
		histOpts[opt.OptionName()] = opt
	}
	if _, ok := histOpts["query"]; !ok {
		t.Fatalf("/history missing query option: %+v", got["history"].Options)
	}
	limitOpt, ok := histOpts["limit"].(discord.ApplicationCommandOptionInt)
	if !ok || limitOpt.MinValue == nil || *limitOpt.MinValue != 1 || limitOpt.MaxValue == nil || *limitOpt.MaxValue != 25 {
		t.Fatalf("/history limit option should be Int 1-25: %+v", histOpts["limit"])
	}

	// Verify /move has from and to with MinValue=1.
	if len(got["move"].Options) != 2 {
		t.Fatalf("/move option count = %d, want 2", len(got["move"].Options))
	}
	for _, opt := range got["move"].Options {
		intOpt, ok := opt.(discord.ApplicationCommandOptionInt)
		if !ok || intOpt.MinValue == nil || *intOpt.MinValue != 1 {
			t.Fatalf("/move option %q should be Int with MinValue=1: %+v", opt.OptionName(), opt)
		}
	}

	// Verify /seek has required position string option.
	if len(got["seek"].Options) != 1 || got["seek"].Options[0].OptionName() != "position" {
		t.Fatalf("/seek options = %+v, want [position]", got["seek"].Options)
	}
}

func TestFormatDurationMsAndQueueAddMessages(t *testing.T) {
	if got := formatDurationMs(90_000); got != "1:30" {
		t.Fatalf("formatDurationMs(90s) = %q, want 1:30", got)
	}
	if got := formatDurationMs(3_723_000); got != "1:02:03" {
		t.Fatalf("formatDurationMs(1h2m3s) = %q, want 1:02:03", got)
	}

	single := formatQueueAddMessage(&QueueAddResult{
		Item:          state.QueueItem{Source: "soundcloud", Title: "LoFi", Artist: "ChilledCow", DurationMs: 120000},
		TrackCount:    1,
		PlayNext:      true,
		QueuePosition: 1,
	})
	if !strings.Contains(single, "play next") || !strings.Contains(single, "#1") {
		t.Fatalf("unexpected play_next single message: %q", single)
	}

	pl := formatQueueAddMessage(&QueueAddResult{
		Item:       state.QueueItem{Source: "soundcloud", Title: "Track 1", DurationMs: 180000},
		TrackCount: 50,
		IsPlaylist: true,
		Truncated:  true,
		StartedNow: true,
	})
	if !strings.Contains(pl, "50") || !strings.Contains(pl, "capped at 50") || !strings.Contains(pl, "49") {
		t.Fatalf("unexpected truncated playlist message: %q", pl)
	}

	ytMatchedSingle := formatQueueAddMessage(&QueueAddResult{
		Item:               state.QueueItem{Source: "spotify", Title: "Get Lucky", Artist: "Daft Punk", DurationMs: 248000},
		TrackCount:         1,
		MatchedFromYouTube: true,
		StartedNow:         true,
	})
	if !strings.Contains(ytMatchedSingle, "Spotify, matched from YouTube") {
		t.Fatalf("expected matched from YouTube indicator in single message, got: %q", ytMatchedSingle)
	}

	ytMatchedPlaylist := formatQueueAddMessage(&QueueAddResult{
		Item:               state.QueueItem{Source: "spotify", Title: "Track 1", DurationMs: 180000},
		TrackCount:         3,
		IsPlaylist:         true,
		MatchedFromYouTube: true,
		StartedNow:         true,
	})
	if !strings.Contains(ytMatchedPlaylist, "Loaded **3** tracks (matched from YouTube)") {
		t.Fatalf("expected matched from YouTube indicator in playlist message, got: %q", ytMatchedPlaylist)
	}
}

func TestOnComponentInteraction_EnforcesGuildAndMemberACL(t *testing.T) {
	allowedGuild := snowflake.ID(100)
	disallowedGuild := snowflake.ID(200)
	allowedUser := snowflake.ID(300)
	blockedUser := snowflake.ID(400)

	b := &Bot{
		access: NewAccessControl(
			[]snowflake.ID{allowedGuild},
			map[snowflake.ID]struct{}{allowedUser: {}},
			nil,
		),
		log:      slog.New(slog.DiscardHandler),
		sessions: newSessionRegistry(),
	}

	newButtonEvent := func(gid snowflake.ID, uid snowflake.ID, customID string, captured *string) *events.ComponentInteractionCreate {
		var ci discord.ComponentInteraction
		raw := `{"type":3,"id":"1","application_id":"2","token":"tok","version":1,"guild_id":"` + gid.String() + `","member":{"user":{"id":"` + uid.String() + `","username":"tester"},"roles":[]},"data":{"component_type":2,"custom_id":"` + customID + `"}}`
		if err := ci.UnmarshalJSON([]byte(raw)); err != nil {
			t.Fatalf("UnmarshalJSON ComponentInteraction: %v", err)
		}
		return &events.ComponentInteractionCreate{
			ComponentInteraction: ci,
			Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
				if respType == discord.InteractionResponseTypeCreateMessage {
					if mc, ok := data.(discord.MessageCreate); ok {
						*captured = mc.Content
					}
				}
				return nil
			},
		}
	}

	// Disallowed guild is rejected ephemerally.
	var reply string
	b.onComponentInteraction(newButtonEvent(disallowedGuild, allowedUser, "mb:ctrl:status:toggle", &reply))
	if !strings.Contains(reply, "not enabled for this server") {
		t.Fatalf("disallowed guild reply = %q", reply)
	}

	// Unauthorized member in allowed guild is rejected ephemerally.
	reply = ""
	b.onComponentInteraction(newButtonEvent(allowedGuild, blockedUser, "mb:ctrl:queue:shuffle", &reply))
	if !strings.Contains(reply, "not authorized") {
		t.Fatalf("unauthorized user reply = %q", reply)
	}

	// Unrecognized custom ID is ignored silently.
	reply = ""
	b.onComponentInteraction(newButtonEvent(disallowedGuild, blockedUser, "other:button", &reply))
	if reply != "" {
		t.Fatalf("expected unknown button ID to be ignored, got reply %q", reply)
	}
}

func TestWaitForSpotifyControlSync_WaitsForAsyncTrackAndStateChange(t *testing.T) {
	guildID := snowflake.ID(6101)
	chanID := snowflake.ID(6102)
	userID := snowflake.ID(6103)

	fake := &fakeSession{
		status: &spotify.Status{
			Connected: true,
			Track: &spotify.TrackInfo{
				URI:        "spotify:track:old",
				Name:       "Survive",
				Artists:    []string{"Rise Against"},
				Album:      "The Sufferer & The Witness",
				DurationMs: 220000,
				PositionMs: 2000,
			},
		},
	}

	sess := guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		spSession:   fake,
	}

	b := &Bot{
		cfg:      &config.Config{SpotifyDeviceName: "Discord Music Bot", SpotifyInitialVolume: 80},
		spotify:  &fakeSpotifyManager{},
		log:      slog.New(slog.DiscardHandler),
		sessions: newSessionRegistry(),
	}
	b.sessions.Set(sess)

	ctx := context.Background()
	before := captureSpotifyControlSnapshot(ctx, sess, ctrlActionNext)
	if !before.valid || before.trackURI != "spotify:track:old" {
		t.Fatalf("unexpected before snapshot: %+v", before)
	}

	// Simulate Spotify Web Playback SDK emitting player_state_changed asynchronously after Next().
	go func() {
		time.Sleep(35 * time.Millisecond)
		fake.mu.Lock()
		fake.status = &spotify.Status{
			Connected: true,
			Track: &spotify.TrackInfo{
				URI:        "spotify:track:new",
				Name:       "Prayer of the Refugee",
				Artists:    []string{"Rise Against"},
				Album:      "The Sufferer & The Witness",
				DurationMs: 199000,
				PositionMs: 100,
			},
		}
		fake.mu.Unlock()
	}()

	waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	waitForSpotifyControlSync(waitCtx, fake, ctrlActionNext, before, 10*time.Millisecond)

	embed, _, err := b.buildStatusMessage(ctx, guildID, userID)
	if err != nil {
		t.Fatalf("buildStatusMessage after Next sync: %v", err)
	}
	if !strings.Contains(embed.Description, "Prayer of the Refugee") {
		t.Fatalf("expected status embed to reflect new track after Next, got %q", embed.Description)
	}

	// Previous restarting the same track (>3s -> <2s) should also be detected without waiting for full timeout.
	fake.mu.Lock()
	fake.status = &spotify.Status{
		Connected: true,
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:new",
			Name:       "Prayer of the Refugee",
			Artists:    []string{"Rise Against"},
			Album:      "The Sufferer & The Witness",
			DurationMs: 199000,
			PositionMs: 45000,
		},
	}
	fake.mu.Unlock()
	beforePrev := captureSpotifyControlSnapshot(ctx, sess, ctrlActionPrev)
	go func() {
		time.Sleep(25 * time.Millisecond)
		fake.mu.Lock()
		fake.status = &spotify.Status{
			Connected: true,
			Track: &spotify.TrackInfo{
				URI:        "spotify:track:new",
				Name:       "Prayer of the Refugee",
				Artists:    []string{"Rise Against"},
				Album:      "The Sufferer & The Witness",
				DurationMs: 199000,
				PositionMs: 200,
			},
		}
		fake.mu.Unlock()
	}()
	start := time.Now()
	prevCtx, prevCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer prevCancel()
	waitForSpotifyControlSync(prevCtx, fake, ctrlActionPrev, beforePrev, 10*time.Millisecond)
	if elapsed := time.Since(start); elapsed >= 300*time.Millisecond {
		t.Fatalf("expected Previous track-restart sync to return promptly, took %v", elapsed)
	}

	// Toggle waiting for Paused flip.
	beforeToggle := captureSpotifyControlSnapshot(ctx, sess, ctrlActionToggle)
	go func() {
		time.Sleep(25 * time.Millisecond)
		fake.mu.Lock()
		fake.status = &spotify.Status{
			Connected: true,
			Paused:    true,
			Track: &spotify.TrackInfo{
				URI:        "spotify:track:new",
				Name:       "Prayer of the Refugee",
				Artists:    []string{"Rise Against"},
				Album:      "The Sufferer & The Witness",
				DurationMs: 199000,
				PositionMs: 200,
			},
		}
		fake.mu.Unlock()
	}()
	togCtx, togCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer togCancel()
	waitForSpotifyControlSync(togCtx, fake, ctrlActionToggle, beforeToggle, 10*time.Millisecond)
	if !isSessionPaused(ctx, sess) {
		t.Fatal("expected paused state after toggle sync")
	}
}

func TestLiveStatusMenu_AutoUpdatesOnQueVolumeAndLeave(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "live_menu.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	guildID := snowflake.ID(7101)
	voiceChanID := snowflake.ID(7102)
	textChanID := snowflake.ID(7103)
	msgID := snowflake.ID(7104)
	userID := snowflake.ID(7105)

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{
			status: &spotify.Status{Connected: false, Stopped: true, Volume: 70, VolumeSteps: 100},
		},
		sinkName:  "mb_menu",
		audioOnly: true,
	}
	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/band/m1": {
				Source: media.SourceSoundCloud, URL: "https://soundcloud.com/band/m1",
				Title: "Menu Song 1", Artist: "Band A", DurationMs: 180000,
			},
			"https://soundcloud.com/band/m2": {
				Source: media.SourceSoundCloud, URL: "https://soundcloud.com/band/m2",
				Title: "Menu Song 2", Artist: "Band B", DurationMs: 210000,
			},
		},
	}
	player := &fakeExtPlayer{}

	updates := make(chan discord.MessageUpdate, 16)
	b := &Bot{
		cfg:             &config.Config{SpotifyDeviceName: "Discord Music Bot", SpotifyInitialVolume: 70},
		access:          NewAccessControl(nil, nil, nil),
		spotify:         &fakeSpotifyManager{},
		store:           st,
		resolver:        res,
		extPlayer:       player,
		log:             slog.New(slog.DiscardHandler),
		sessions:        newSessionRegistry(),
		leaveTimers:     make(map[snowflake.ID]*time.Timer),
		leaveTimerGen:   make(map[snowflake.ID]uint64),
		statusMenus:     make(map[snowflake.ID]statusMenuRef),
		lastMenuSpotKey: make(map[snowflake.ID]string),
		statusMenuUpdater: func(chID, mID snowflake.ID, upd discord.MessageUpdate) error {
			if chID == textChanID && mID == msgID {
				updates <- upd
			}
			return nil
		},
	}

	qc := b.newGuildQueueCoordinator(guildID, 70, sp, nil)
	qc.tailDrainWait = 0
	defer qc.Close()

	sess := guildSession{
		guildID:     guildID,
		channelID:   voiceChanID,
		ownerUserID: userID,
		audioOnly:   true,
		spSession:   sp,
		queue:       qc,
	}
	b.sessions.Set(sess)
	b.setStatusMenu(guildID, textChanID, msgID, userID)

	ctx := context.Background()
	// Enqueue first song -> starts playing & triggers live Main Menu update.
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/band/m1", userID.String(), false); err != nil {
		t.Fatalf("Enqueue m1: %v", err)
	}
	select {
	case upd := <-updates:
		if upd.Embeds == nil || len(*upd.Embeds) != 1 || !strings.Contains((*upd.Embeds)[0].Description, "Menu Song 1") {
			t.Fatalf("expected live menu update with Menu Song 1, got %+v", upd.Embeds)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live status menu update after track start")
	}

	// Enqueue second song + refresh -> Main Menu shows Menu Song 2 in Up Next!
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/band/m2", userID.String(), false); err != nil {
		t.Fatalf("Enqueue m2: %v", err)
	}
	b.refreshStatusMenu(ctx, guildID)
	select {
	case upd := <-updates:
		emb := (*upd.Embeds)[0]
		foundUpNext := false
		for _, f := range emb.Fields {
			if strings.HasPrefix(f.Name, "Up Next") && strings.Contains(f.Value, "Menu Song 2") {
				foundUpNext = true
				break
			}
		}
		if !foundUpNext {
			t.Fatalf("expected live status menu to show Menu Song 2 in Up Next, fields=%+v", emb.Fields)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live status menu update after /que")
	}

	// Vol + button increases volume by 10% (70 -> 80).
	if err := b.executeControlAction(ctx, sess, ctrlActionVolUp); err != nil {
		t.Fatalf("executeControlAction(volup): %v", err)
	}
	if ext := qc.ExternalStatus(); ext == nil || ext.Volume != 80 {
		t.Fatalf("expected volume 80 after Vol +, got %+v", ext)
	}

	// Leave button tears down session, saves LastPlayback, and updates Main Menu to Idle with /rejoin hint.
	if err := b.executeControlAction(ctx, sess, ctrlActionLeave); err != nil {
		t.Fatalf("executeControlAction(leave): %v", err)
	}
	if _, active := b.sessions.GetByGuild(guildID); active {
		t.Fatal("expected session removed after Leave button")
	}
	last, err := st.GetLastPlayback(ctx, guildID.String())
	if err != nil || last == nil || last.ExtURL != "https://soundcloud.com/band/m1" {
		t.Fatalf("expected LastPlayback saved on Leave with m1, got (%+v, %v)", last, err)
	}
	select {
	case upd := <-updates:
		emb := (*upd.Embeds)[0]
		if upd.Components != nil && len(*upd.Components) != 0 {
			t.Fatalf("expected idle Main Menu to clear buttons, got %d rows", len(*upd.Components))
		}
		hasRejoinHint := false
		for _, f := range emb.Fields {
			if f.Name == "Last Played (24h)" && strings.Contains(f.Value, "Menu Song 1") {
				hasRejoinHint = true
				break
			}
		}
		if !hasRejoinHint {
			t.Fatalf("expected idle Main Menu to show Last Played (24h) hint, fields=%+v", emb.Fields)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for idle Main Menu update after Leave")
	}
}

func TestRejoin_ResumesSavedExternalAndSpotifyPlayback(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "rejoin.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	guildID := snowflake.ID(7201)
	voiceChanID := snowflake.ID(7202)
	userID := snowflake.ID(7203)

	// 1) Audio-only SoundCloud rejoin.
	aoSess := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true}},
		sinkName:    "mb_rejoin_ao",
		audioOnly:   true,
	}
	spSess := &fakeSession{
		status: &spotify.Status{
			Connected: true,
			Track:     &spotify.TrackInfo{URI: "spotify:track:rejoinSP", Name: "Spotify Track"},
		},
	}
	mgr := &fakeSpotifyManager{
		linkedUsers: map[string]spotify.LinkStatus{
			userID.String(): {Linked: true, Username: "tester"},
		},
		newAudioOnlySess: func(string) spotify.Session { return aoSess },
		newSpotifySess:   func(string, string) spotify.Session { return spSess },
	}
	player := &fakeExtPlayer{}
	b := &Bot{
		cfg:                 &config.Config{SpotifyDeviceName: "Discord Music Bot", SpotifyInitialVolume: 80},
		spotify:             mgr,
		store:               st,
		extPlayer:           player,
		log:                 slog.New(slog.DiscardHandler),
		sessions:            newSessionRegistry(),
		idleLeaveConfigured: true,
		leaveTimers:         make(map[snowflake.ID]*time.Timer),
		leaveTimerGen:       make(map[snowflake.ID]uint64),
		statusMenus:         make(map[snowflake.ID]statusMenuRef),
		lastMenuSpotKey:     make(map[snowflake.ID]string),
		voiceConnector: func(_ context.Context, _, _ snowflake.ID) (voice.Conn, error) {
			return nil, nil
		},
	}

	extLast := state.LastPlayback{
		GuildID:       guildID.String(),
		OwnerUserID:   userID.String(),
		Volume:        65,
		AudioOnly:     true,
		ExtSource:     "soundcloud",
		ExtURL:        "https://soundcloud.com/ch/rejoin-sc",
		ExtTitle:      "Rejoin Song",
		ExtArtist:     "Channel",
		ExtDurationMs: 240000,
		ExtPositionMs: 42000,
	}
	msg, err := b.rejoinGuildFromLastPlayback(guildID, voiceChanID, userID, extLast, true)
	if err != nil {
		t.Fatalf("rejoinGuildFromLastPlayback(external) error: %v", err)
	}
	if !strings.Contains(msg, "Rejoin Song") {
		t.Fatalf("unexpected rejoin message: %q", msg)
	}
	player.mu.Lock()
	gotOpts := append([]media.StartOptions(nil), player.opts...)
	player.mu.Unlock()
	if len(gotOpts) != 1 || gotOpts[0].TrackURL != extLast.ExtURL || gotOpts[0].StartPosMs != 42000 {
		t.Fatalf("expected external stream resumed at 42000ms, got %+v", gotOpts)
	}
	b.leaveGuildSession(guildID, "cleanup")

	// 2) Spotify rejoin.
	spLast := state.LastPlayback{
		GuildID:     guildID.String(),
		OwnerUserID: userID.String(),
		Volume:      55,
		ContextURI:  "spotify:playlist:pl1",
		TrackURI:    "spotify:track:rejoinSP",
		TrackTitle:  "Spotify Track",
		TrackArtist: "Artist",
		PositionMs:  33000,
	}
	msg, err = b.rejoinGuildFromLastPlayback(guildID, voiceChanID, userID, spLast, false)
	if err != nil {
		t.Fatalf("rejoinGuildFromLastPlayback(spotify) error: %v", err)
	}
	if !strings.Contains(msg, "Spotify Track") {
		t.Fatalf("unexpected Spotify rejoin message: %q", msg)
	}
	spSess.mu.Lock()
	resumes := append([]struct {
		contextURI string
		trackURI   string
		positionMs int64
	}(nil), spSess.resumeCalls...)
	spSess.mu.Unlock()
	if len(resumes) != 1 || resumes[0].trackURI != "spotify:track:rejoinSP" || resumes[0].positionMs != 33000 {
		t.Fatalf("expected Spotify ResumePlayback at 33000ms, got %+v", resumes)
	}
	b.leaveGuildSession(guildID, "cleanup")

	// 3) Completed SoundCloud track moved to history before idle disconnect is still saved for /rejoin at 0ms.
	qc := newQueueCoordinator(guildID.String(), 72, st, aoSess, nil, player, slog.New(slog.DiscardHandler))
	defer qc.Close()
	qc.mu.Lock()
	qc.history = append(qc.history, state.QueueItem{
		GuildID:    guildID.String(),
		Source:     "soundcloud",
		URL:        "https://soundcloud.com/ch/finished-sc",
		Title:      "Finished Song",
		Artist:     "Finished Band",
		DurationMs: 185000,
	})
	qc.mu.Unlock()
	b.saveLastPlaybackBeforeLeave(guildSession{
		guildID:     guildID,
		channelID:   voiceChanID,
		ownerUserID: userID,
		audioOnly:   true,
		spSession:   aoSess,
		queue:       qc,
	})
	gotHist, err := st.GetLastPlayback(context.Background(), guildID.String())
	if err != nil || gotHist == nil {
		t.Fatalf("GetLastPlayback after completed track = (%+v, %v)", gotHist, err)
	}
	if gotHist.ExtURL != "https://soundcloud.com/ch/finished-sc" || gotHist.ExtPositionMs != 0 || gotHist.Volume != 72 {
		t.Fatalf("unexpected LastPlayback from completed history: %+v", gotHist)
	}
}
