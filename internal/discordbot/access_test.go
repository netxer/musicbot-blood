package discordbot

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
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
}
