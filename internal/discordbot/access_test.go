package discordbot

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/config"
)

func TestAccessControl_GuildAllowlist(t *testing.T) {
	openAC := NewAccessControl(nil, nil, nil)
	if !openAC.IsGuildAllowed(1) || !openAC.IsGuildAllowed(2) {
		t.Fatal("open AccessControl should allow all guilds")
	}

	restrictedAC := NewAccessControl([]snowflake.ID{100, 200}, nil, nil)
	if !restrictedAC.IsGuildAllowed(100) || !restrictedAC.IsGuildAllowed(200) {
		t.Fatal("expected configured guilds to be allowed")
	}
	if restrictedAC.IsGuildAllowed(300) {
		t.Fatal("expected unconfigured guild 300 to be rejected")
	}
}

func TestAccessControl_MemberAndForceTakeover(t *testing.T) {
	// Open ACL mode: anyone can use bot, only admins/manage-guild can force takeover.
	openAC := NewAccessControl(nil, nil, nil)
	if !openAC.IsMemberAuthorized(10, nil) {
		t.Fatal("expected open mode to authorize any member")
	}
	if openAC.CanForceTakeover(10, nil, discord.PermissionSendMessages) {
		t.Fatal("expected regular member not to be allowed force takeover in open mode")
	}
	if !openAC.CanForceTakeover(10, nil, discord.PermissionManageGuild) {
		t.Fatal("expected ManageGuild to allow force takeover in open mode")
	}
	if !openAC.CanForceTakeover(10, nil, discord.PermissionAdministrator) {
		t.Fatal("expected Administrator to allow force takeover in open mode")
	}

	// Restricted ACL mode: only listed users/roles allowed; listed members may force takeover.
	users := map[snowflake.ID]struct{}{42: {}}
	roles := map[snowflake.ID]struct{}{99: {}}
	acl := NewAccessControl([]snowflake.ID{1}, users, roles)

	if acl.IsMemberAuthorized(7, []snowflake.ID{8, 9}) {
		t.Fatal("expected unlisted user without allowed role to be denied")
	}
	if !acl.IsMemberAuthorized(42, nil) {
		t.Fatal("expected listed user 42 to be authorized")
	}
	if !acl.IsMemberAuthorized(7, []snowflake.ID{8, 99}) {
		t.Fatal("expected user with listed role 99 to be authorized")
	}
	if acl.CanForceTakeover(7, []snowflake.ID{8}, discord.PermissionAdministrator) {
		t.Fatal("unauthorized user must not force takeover even with Discord Administrator")
	}
	if !acl.CanForceTakeover(42, nil, 0) {
		t.Fatal("explicitly allowed user should be permitted force takeover")
	}
}

func TestInviteURL(t *testing.T) {
	got := InviteURL(snowflake.ID(123456789012345678))
	want := "https://discord.com/oauth2/authorize?client_id=123456789012345678&permissions=3146752&integration_type=0&scope=bot%20applications.commands"
	if got != want {
		t.Fatalf("InviteURL() = %q, want %q", got, want)
	}

	var nilBot *Bot
	if nilBot.InviteURL() != "" {
		t.Fatalf("nil Bot.InviteURL() = %q, want empty", nilBot.InviteURL())
	}
	if (&Bot{}).InviteURL() != "" {
		t.Fatalf("Bot without client InviteURL() = %q, want empty", (&Bot{}).InviteURL())
	}
	b := &Bot{client: &bot.Client{ApplicationID: snowflake.ID(123456789012345678)}}
	if b.InviteURL() != want {
		t.Fatalf("Bot.InviteURL() = %q, want %q", b.InviteURL(), want)
	}

	// Open mode exposes InviteURL in WebMetrics; GUILD_IDS allowlist hides it.
	openBot := &Bot{cfg: &config.Config{}, client: &bot.Client{ApplicationID: snowflake.ID(123456789012345678)}}
	if got := openBot.WebMetrics().InviteURL; got != want {
		t.Fatalf("open WebMetrics().InviteURL = %q, want %q", got, want)
	}
	restrictedBot := &Bot{cfg: &config.Config{GuildIDs: []snowflake.ID{1}}, client: &bot.Client{ApplicationID: snowflake.ID(123456789012345678)}}
	if got := restrictedBot.WebMetrics().InviteURL; got != "" {
		t.Fatalf("restricted WebMetrics().InviteURL = %q, want empty", got)
	}
}

func TestBuildInviteMessage(t *testing.T) {
	appID := snowflake.ID(123456789012345678)
	wantURL := InviteURL(appID)

	b := &Bot{cfg: &config.Config{}}
	msg, err := b.buildInviteMessage(appID, false)
	if err != nil {
		t.Fatalf("buildInviteMessage(ephemeral): %v", err)
	}
	if msg.Flags&discord.MessageFlagEphemeral == 0 {
		t.Fatal("expected ephemeral flag when public=false")
	}
	if len(msg.Embeds) != 1 || !strings.Contains(msg.Embeds[0].Description, wantURL) {
		t.Fatalf("expected embed with invite URL %q, got %+v", wantURL, msg.Embeds)
	}
	if strings.Contains(msg.Embeds[0].Description, "GUILD_IDS") {
		t.Fatalf("did not expect GUILD_IDS notice when GuildIDs is empty: %q", msg.Embeds[0].Description)
	}
	if len(msg.Components) != 1 {
		t.Fatalf("expected 1 action row, got %d", len(msg.Components))
	}
	row := msg.Components[0].(discord.ActionRowComponent)
	btn := row.Components[0].(discord.ButtonComponent)
	if btn.Style != discord.ButtonStyleLink || btn.URL != wantURL || btn.Label != "Add Bot to Server" {
		t.Fatalf("unexpected invite link button: %+v", btn)
	}

	// Public with GUILD_IDS configured -> non-ephemeral and includes GUILD_IDS note.
	bRestricted := &Bot{cfg: &config.Config{GuildIDs: []snowflake.ID{111}}}
	pubMsg, err := bRestricted.buildInviteMessage(appID, true)
	if err != nil {
		t.Fatalf("buildInviteMessage(public): %v", err)
	}
	if pubMsg.Flags&discord.MessageFlagEphemeral != 0 {
		t.Fatal("did not expect ephemeral flag when public=true")
	}
	if !strings.Contains(pubMsg.Embeds[0].Description, "GUILD_IDS") {
		t.Fatalf("expected GUILD_IDS notice in restricted mode: %q", pubMsg.Embeds[0].Description)
	}

	if _, err := b.buildInviteMessage(0, false); err == nil {
		t.Fatal("expected error when appID is 0")
	}
}

func TestOnApplicationCommand_InviteCommand(t *testing.T) {
	allowedGuild := snowflake.ID(100)
	disallowedGuild := snowflake.ID(200)
	appID := snowflake.ID(999)

	b := &Bot{
		cfg:      &config.Config{GuildIDs: []snowflake.ID{allowedGuild}},
		access:   NewAccessControl([]snowflake.ID{allowedGuild}, nil, nil),
		log:      slog.New(slog.DiscardHandler),
		sessions: newSessionRegistry(),
		client:   &bot.Client{ApplicationID: appID},
	}

	runSlash := func(rawJSON string) discord.MessageCreate {
		var aci discord.ApplicationCommandInteraction
		if err := aci.UnmarshalJSON([]byte(rawJSON)); err != nil {
			t.Fatalf("UnmarshalJSON ApplicationCommandInteraction: %v", err)
		}
		var (
			wg  sync.WaitGroup
			got discord.MessageCreate
		)
		wg.Add(1)
		e := &events.ApplicationCommandInteractionCreate{
			ApplicationCommandInteraction: aci,
			Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
				if mc, ok := data.(discord.MessageCreate); ok {
					got = mc
				}
				wg.Done()
				return nil
			},
		}
		b.onApplicationCommand(e)
		wg.Wait()
		return got
	}

	// /invite in disallowed guild is rejected.
	badGuildInvite := runSlash(`{"type":2,"id":"3","application_id":"` + appID.String() + `","token":"tok","version":1,"guild_id":"` + disallowedGuild.String() + `","member":{"user":{"id":"300","username":"tester"},"roles":[]},"data":{"id":"10","name":"invite","type":1}}`)
	if !strings.Contains(badGuildInvite.Content, "not enabled for this server") {
		t.Fatalf("expected disallowed guild rejection, got %q", badGuildInvite.Content)
	}

	// /invite with public=true in allowed guild sends public embed + link button.
	okGuildInvite := runSlash(`{"type":2,"id":"4","application_id":"` + appID.String() + `","token":"tok","version":1,"guild_id":"` + allowedGuild.String() + `","member":{"user":{"id":"300","username":"tester"},"roles":[]},"data":{"id":"10","name":"invite","type":1,"options":[{"name":"public","type":5,"value":true}]}}`)
	if okGuildInvite.Flags&discord.MessageFlagEphemeral != 0 || len(okGuildInvite.Embeds) != 1 || len(okGuildInvite.Components) != 1 {
		t.Fatalf("expected public guild /invite with embed and link button, got flags=%v embeds=%d comps=%d", okGuildInvite.Flags, len(okGuildInvite.Embeds), len(okGuildInvite.Components))
	}
}

func TestBuildStatusMessage_InviteButtonVisibility(t *testing.T) {
	appID := snowflake.ID(123456789012345678)
	wantURL := InviteURL(appID)

	// Open mode (no GUILD_IDS) with initialized client shows Invite Bot button on idle Main Menu.
	openBot := &Bot{
		cfg:      &config.Config{},
		log:      slog.New(slog.DiscardHandler),
		sessions: newSessionRegistry(),
		client:   &bot.Client{ApplicationID: appID},
	}
	_, openComps, err := openBot.buildStatusMessage(context.Background(), snowflake.ID(1), snowflake.ID(2))
	if err != nil {
		t.Fatalf("buildStatusMessage(open): %v", err)
	}
	if len(openComps) != 1 {
		t.Fatalf("expected 1 action row on idle Main Menu in open mode, got %d", len(openComps))
	}
	btn := openComps[0].(discord.ActionRowComponent).Components[0].(discord.ButtonComponent)
	if btn.Style != discord.ButtonStyleLink || btn.URL != wantURL || btn.Label != "Invite Bot" {
		t.Fatalf("unexpected idle Main Menu invite button: %+v", btn)
	}

	// Restricted mode (GUILD_IDS set) hides Invite Bot button on Main Menu.
	restrictedBot := &Bot{
		cfg:      &config.Config{GuildIDs: []snowflake.ID{1}},
		log:      slog.New(slog.DiscardHandler),
		sessions: newSessionRegistry(),
		client:   &bot.Client{ApplicationID: appID},
	}
	_, restrictedComps, err := restrictedBot.buildStatusMessage(context.Background(), snowflake.ID(1), snowflake.ID(2))
	if err != nil {
		t.Fatalf("buildStatusMessage(restricted): %v", err)
	}
	if len(restrictedComps) != 0 {
		t.Fatalf("expected 0 action rows on idle Main Menu when GUILD_IDS is set, got %d", len(restrictedComps))
	}

	// Active status action row appends Invite Bot button when URL is non-empty.
	rowWithInvite := buildStatusMenuActionRow(wantURL)
	if len(rowWithInvite.Components) != 5 {
		t.Fatalf("expected 5 buttons with invite URL, got %d", len(rowWithInvite.Components))
	}
	lastBtn := rowWithInvite.Components[4].(discord.ButtonComponent)
	if lastBtn.Style != discord.ButtonStyleLink || lastBtn.URL != wantURL {
		t.Fatalf("expected 5th button to be invite link, got %+v", lastBtn)
	}
	rowWithoutInvite := buildStatusMenuActionRow("")
	if len(rowWithoutInvite.Components) != 4 {
		t.Fatalf("expected 4 buttons without invite URL, got %d", len(rowWithoutInvite.Components))
	}
}
