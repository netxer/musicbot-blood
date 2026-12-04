package discordbot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/media"
	"musicbot/internal/state"
)

const (
	youtubeRedColor        = 0xFF0000
	maxCookieAttachmentLen = 2 * 1024 * 1024 // 2 MiB safety cap
)

// YouTubeCookieDBStore is the optional subset of state.Store that persists per-user YouTube cookies in SQLite.
type YouTubeCookieDBStore interface {
	SaveYouTubeCookies(ctx context.Context, rec state.YouTubeCookieRecord) error
	GetYouTubeCookies(ctx context.Context, discordUserID string) (*state.YouTubeCookieRecord, error)
	DeleteYouTubeCookies(ctx context.Context, discordUserID string) error
	YouTubeLinkStatus(ctx context.Context, discordUserID string) (linked bool, accountLabel string, updatedAt time.Time, err error)
}

type stateYouTubeCookieAdapter struct {
	db YouTubeCookieDBStore
}

func newStateYouTubeCookieAdapter(store SessionStore) media.YouTubeCookieStore {
	if store == nil {
		return nil
	}
	db, ok := store.(YouTubeCookieDBStore)
	if !ok || db == nil {
		return nil
	}
	return &stateYouTubeCookieAdapter{db: db}
}

func (a *stateYouTubeCookieAdapter) LoadUserYouTubeCookies(ctx context.Context, userIDs ...string) (string, []media.BrowserCookie, time.Time, error) {
	if a == nil || a.db == nil {
		return "", nil, time.Time{}, nil
	}
	for _, uid := range media.DedupeNonEmptyStrings(userIDs...) {
		rec, err := a.db.GetYouTubeCookies(ctx, uid)
		if err != nil {
			return "", nil, time.Time{}, err
		}
		if rec == nil || strings.TrimSpace(rec.CookiesJSON) == "" {
			continue
		}
		cookies, err := media.UnmarshalCookiesJSON(rec.CookiesJSON)
		if err != nil {
			continue
		}
		filtered := media.FilterYouTubeCookies(cookies, time.Now())
		if len(filtered) > 0 {
			return uid, filtered, rec.UpdatedAt, nil
		}
	}
	return "", nil, time.Time{}, nil
}

func (a *stateYouTubeCookieAdapter) SaveUserYouTubeCookies(ctx context.Context, discordUserID, accountLabel string, cookies []media.BrowserCookie, updatedAt time.Time) error {
	if a == nil || a.db == nil {
		return fmt.Errorf("SQLite store unavailable")
	}
	raw, err := media.MarshalCookiesJSON(cookies)
	if err != nil {
		return err
	}
	return a.db.SaveYouTubeCookies(ctx, state.YouTubeCookieRecord{
		DiscordUserID: discordUserID,
		AccountLabel:  accountLabel,
		CookiesJSON:   raw,
		UpdatedAt:     updatedAt,
	})
}

func (a *stateYouTubeCookieAdapter) DeleteUserYouTubeCookies(ctx context.Context, discordUserID string) error {
	if a == nil || a.db == nil {
		return nil
	}
	return a.db.DeleteYouTubeCookies(ctx, discordUserID)
}

func (a *stateYouTubeCookieAdapter) UserYouTubeLinkStatus(ctx context.Context, discordUserID string) (bool, string, time.Time, error) {
	if a == nil || a.db == nil {
		return false, "", time.Time{}, nil
	}
	return a.db.YouTubeLinkStatus(ctx, discordUserID)
}

func (b *Bot) youtubeLinkStatusText(ctx context.Context, userID snowflake.ID) string {
	if b.ytLink == nil {
		return "Not linked (anonymous playback)"
	}
	linked, label, pending, err := b.ytLink.LinkStatus(ctx, userID.String())
	if err != nil {
		return "Unavailable"
	}
	if linked {
		if label != "" {
			return fmt.Sprintf("Linked (`%s`)", label)
		}
		return "Linked"
	}
	if pending {
		return "Login in progress (run `/ytlink`)"
	}
	return "Not linked (optional — run `/ytlink`)"
}

func (b *Bot) handleYTLink(
	e *events.ApplicationCommandInteractionCreate,
	userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}
	if b.ytLink == nil {
		b.replyEphemeral(e, "YouTube account linking is unavailable (database storage is not initialized).")
		return
	}

	if err := e.DeferCreateMessage(true); err != nil {
		b.log.Warn("failed to defer /ytlink interaction", slog.Any("err", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Optional fallback: import a Netscape cookies.txt attachment directly into SQLite in memory.
	if att, ok := e.SlashCommandInteractionData().OptAttachment("cookies_file"); ok && strings.TrimSpace(att.URL) != "" {
		if att.Size > maxCookieAttachmentLen {
			b.updateDeferredText(e, "Uploaded cookies file is too large (max 2 MiB).")
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, att.URL, nil)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not download uploaded cookies file: %v", err))
			return
		}
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not download uploaded cookies file: %v", err))
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b.updateDeferredText(e, fmt.Sprintf("Could not download uploaded cookies file (HTTP %d).", resp.StatusCode))
			return
		}

		count, err := b.ytLink.ImportCookiesFile(ctx, userID.String(), io.LimitReader(resp.Body, maxCookieAttachmentLen))
		if err != nil {
			b.updateDeferredText(e, fmt.Sprintf("Could not import YouTube cookies: %v", err))
			return
		}
		b.updateDeferredText(e, fmt.Sprintf("YouTube cookies linked (**%d** cookies saved to SQLite for your account)! Your YouTube `/que` requests will now use your session automatically.", count))
		return
	}

	sess, err := b.ytLink.StartLink(ctx, userID.String())
	if err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Could not start YouTube login session: %v\n\nTip: you can also run `/ytlink cookies_file:<cookies.txt>` to import cookies directly into the database.", err))
		return
	}

	embed := discord.Embed{
		Title: "Link Your YouTube Account",
		Description: fmt.Sprintf(
			"[Click here to open your private YouTube login link](%s)\nExpires <t:%d:R>.\n\nSign in directly in your browser through the bot's temporary HTTPS login proxy (a dedicated/secondary Google account is recommended). Once YouTube finishes loading signed-in, your session cookies are captured directly into SQLite under your Discord account and the temporary link expires automatically.\n\nIf you use passkeys/hardware security keys or Google blocks proxy sign-in, export `cookies.txt` and run `/ytlink cookies_file:<file>` instead.\n\nOnly you can see this message.",
			sess.URL,
			sess.ExpiresAt.Unix(),
		),
		Color: youtubeRedColor,
	}
	if _, err := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, e.Token(), discord.MessageUpdate{
		Embeds: &[]discord.Embed{embed},
	}); err != nil {
		b.log.Warn("failed to update /ytlink prompt", slog.Any("err", err))
	}

	go b.watchYTLinkCompletion(e.Token(), sess)
}

func (b *Bot) watchYTLinkCompletion(interactionToken string, sess *media.YouTubeLinkSession) {
	<-sess.Done
	accountLabel, err := sess.Result()

	var msg string
	switch {
	case err == nil:
		if accountLabel != "" {
			msg = fmt.Sprintf("YouTube account linked (**%s**)! Your cookies are saved in SQLite and will be used automatically for your `/que` requests.", accountLabel)
		} else {
			msg = "YouTube account linked! Your cookies are saved in SQLite and will be used automatically for your `/que` requests."
		}
	case errors.Is(err, context.Canceled):
		return
	default:
		msg = fmt.Sprintf("YouTube linking did not complete: %v\nRun `/ytlink` again to try again, or use `/ytlink cookies_file:<file>`.", err)
	}

	emptyEmbeds := []discord.Embed{}
	if _, editErr := b.client.Rest.UpdateInteractionResponse(b.client.ApplicationID, interactionToken, discord.MessageUpdate{
		Content: &msg,
		Embeds:  &emptyEmbeds,
	}); editErr != nil {
		b.log.Debug("could not update ephemeral /ytlink completion message", slog.Any("err", editErr))
	}
}

func (b *Bot) handleYTUnlink(
	e *events.ApplicationCommandInteractionCreate,
	userID snowflake.ID,
	roleIDs []snowflake.ID,
) {
	if !b.access.IsMemberAuthorized(userID, roleIDs) {
		b.replyEphemeral(e, "You are not authorized to control this bot.")
		return
	}
	if b.ytLink == nil {
		b.replyEphemeral(e, "YouTube account linking is unavailable.")
		return
	}

	if err := e.DeferCreateMessage(true); err != nil {
		b.log.Warn("failed to defer /ytunlink interaction", slog.Any("err", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := b.ytLink.Unlink(ctx, userID.String()); err != nil {
		b.updateDeferredText(e, fmt.Sprintf("Failed to unlink YouTube cookies: %v", err))
		return
	}
	b.updateDeferredText(e, "Your saved YouTube cookies have been deleted from SQLite and cleared from active browser sessions.")
}
