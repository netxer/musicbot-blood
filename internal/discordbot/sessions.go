package discordbot

import (
	"context"
	"sync"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/spotify"
)

type idleMonitor struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (m *idleMonitor) Stop() {
	if m != nil && m.cancel != nil {
		m.cancel()
	}
}

type guildSession struct {
	guildID     snowflake.ID
	channelID   snowflake.ID
	ownerUserID snowflake.ID
	audioOnly   bool
	conn        voice.Conn
	provider    voice.OpusFrameProvider
	spSession   spotify.Session
	benchmark   *songBenchmarkTracker
	queue       *queueCoordinator
	idle        *idleMonitor
}

type sessionRegistry struct {
	mu      sync.Mutex
	byGuild map[snowflake.ID]guildSession
	byUser  map[snowflake.ID]snowflake.ID
}

func newSessionRegistry() *sessionRegistry {
	return &sessionRegistry{
		byGuild: make(map[snowflake.ID]guildSession),
		byUser:  make(map[snowflake.ID]snowflake.ID),
	}
}

func (r *sessionRegistry) GetByGuild(guildID snowflake.ID) (guildSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.byGuild[guildID]
	return s, ok
}

func (r *sessionRegistry) GetByUser(userID snowflake.ID) (guildSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	guildID, ok := r.byUser[userID]
	if !ok {
		return guildSession{}, false
	}
	s, ok := r.byGuild[guildID]
	return s, ok
}

func (r *sessionRegistry) Set(s guildSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.byGuild[s.guildID]; ok && (old.ownerUserID != s.ownerUserID || s.audioOnly) {
		if mappedGuild, exists := r.byUser[old.ownerUserID]; exists && mappedGuild == s.guildID {
			delete(r.byUser, old.ownerUserID)
		}
	}
	if !s.audioOnly {
		if oldGuild, ok := r.byUser[s.ownerUserID]; ok && oldGuild != s.guildID {
			delete(r.byGuild, oldGuild)
		}
		r.byUser[s.ownerUserID] = s.guildID
	}
	r.byGuild[s.guildID] = s
}

func (r *sessionRegistry) UpdateChannel(guildID, channelID snowflake.ID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.byGuild[guildID]
	if !ok {
		return false
	}
	s.channelID = channelID
	r.byGuild[guildID] = s
	return true
}

func (r *sessionRegistry) PopByGuild(guildID snowflake.ID) (guildSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.byGuild[guildID]
	if !ok {
		return guildSession{}, false
	}
	delete(r.byGuild, guildID)
	if mappedGuild, exists := r.byUser[s.ownerUserID]; exists && mappedGuild == guildID {
		delete(r.byUser, s.ownerUserID)
	}
	return s, true
}

func (r *sessionRegistry) PopByUser(userID snowflake.ID) (guildSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	guildID, ok := r.byUser[userID]
	if !ok {
		return guildSession{}, false
	}
	delete(r.byUser, userID)
	s, ok := r.byGuild[guildID]
	if ok {
		delete(r.byGuild, guildID)
	}
	return s, ok
}

func (r *sessionRegistry) PopAll() []guildSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]guildSession, 0, len(r.byGuild))
	for _, s := range r.byGuild {
		out = append(out, s)
	}
	clear(r.byGuild)
	clear(r.byUser)
	return out
}

func (r *sessionRegistry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byGuild)
}
