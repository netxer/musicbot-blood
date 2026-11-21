package discordbot

import (
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

// AccessControl enforces optional guild allowlists, user/role ACLs, and cross-server takeover rules.
type AccessControl struct {
	allowedGuilds map[snowflake.ID]struct{}
	allowedUsers  map[snowflake.ID]struct{}
	allowedRoles  map[snowflake.ID]struct{}
}

// NewAccessControl creates an AccessControl policy from configuration lists/sets.
func NewAccessControl(guildIDs []snowflake.ID, allowedUsers, allowedRoles map[snowflake.ID]struct{}) *AccessControl {
	var guilds map[snowflake.ID]struct{}
	if len(guildIDs) > 0 {
		guilds = make(map[snowflake.ID]struct{}, len(guildIDs))
		for _, id := range guildIDs {
			guilds[id] = struct{}{}
		}
	}
	return &AccessControl{
		allowedGuilds: guilds,
		allowedUsers:  allowedUsers,
		allowedRoles:  allowedRoles,
	}
}

// IsGuildAllowed reports whether commands are permitted in the given guild.
// When no guild allowlist is configured, all guilds are allowed.
func (a *AccessControl) IsGuildAllowed(guildID snowflake.ID) bool {
	if len(a.allowedGuilds) == 0 {
		return true
	}
	_, ok := a.allowedGuilds[guildID]
	return ok
}

// IsMemberAuthorized reports whether the member may control playback/voice commands.
// When neither ALLOWED_USER_IDS nor ALLOWED_ROLE_IDS is set, all members are authorized.
func (a *AccessControl) IsMemberAuthorized(userID snowflake.ID, roleIDs []snowflake.ID) bool {
	if len(a.allowedUsers) == 0 && len(a.allowedRoles) == 0 {
		return true
	}
	if _, ok := a.allowedUsers[userID]; ok {
		return true
	}
	for _, rid := range roleIDs {
		if _, ok := a.allowedRoles[rid]; ok {
			return true
		}
	}
	return false
}

// CanForceTakeover reports whether a member may force-move an active session from another server.
// In open mode (no user/role ACLs configured), Administrator or Manage Server permission is required.
func (a *AccessControl) CanForceTakeover(userID snowflake.ID, roleIDs []snowflake.ID, perms discord.Permissions) bool {
	if !a.IsMemberAuthorized(userID, roleIDs) {
		return false
	}
	if len(a.allowedUsers) > 0 || len(a.allowedRoles) > 0 {
		return true
	}
	return perms.Has(discord.PermissionAdministrator) || perms.Has(discord.PermissionManageGuild)
}
