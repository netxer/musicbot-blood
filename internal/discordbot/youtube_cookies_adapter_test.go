package discordbot

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"

	"musicbot/internal/media"
	"musicbot/internal/state"
)

func TestStateYouTubeCookieAdapter_PriorityOrder(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "yt.db"))
	if err != nil {
		t.Fatalf("state.Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	adapter := newStateYouTubeCookieAdapter(st)
	ctx := context.Background()

	hostCookies := []media.BrowserCookie{
		{Name: "SID", Value: "host-sid", Domain: ".youtube.com", Path: "/", Secure: true},
		{Name: "SAPISID", Value: "host-sapi", Domain: ".youtube.com", Path: "/", Secure: true},
	}
	reqCookies := []media.BrowserCookie{
		{Name: "SID", Value: "req-sid", Domain: ".youtube.com", Path: "/", Secure: true},
		{Name: "SAPISID", Value: "req-sapi", Domain: ".youtube.com", Path: "/", Secure: true},
	}

	if err := adapter.SaveUserYouTubeCookies(ctx, "host-1", "HostAcct", hostCookies, time.Now().UTC()); err != nil {
		t.Fatalf("Save host cookies: %v", err)
	}
	if err := adapter.SaveUserYouTubeCookies(ctx, "req-1", "ReqAcct", reqCookies, time.Now().UTC()); err != nil {
		t.Fatalf("Save req cookies: %v", err)
	}

	// Requester takes priority over host.
	owner, got, _, err := adapter.LoadUserYouTubeCookies(ctx, "req-1", "host-1")
	if err != nil || owner != "req-1" || len(got) != 2 || got[0].Value != "req-sid" {
		t.Fatalf("requester priority = (%q, %+v, %v)", owner, got, err)
	}

	// Unlinked requester falls back to host.
	owner, got, _, err = adapter.LoadUserYouTubeCookies(ctx, "unlinked", "host-1")
	if err != nil || owner != "host-1" || len(got) != 2 || got[0].Value != "host-sid" {
		t.Fatalf("host fallback = (%q, %+v, %v)", owner, got, err)
	}

	// Neither linked returns empty/anonymous.
	owner, got, _, err = adapter.LoadUserYouTubeCookies(ctx, "unlinked-1", "unlinked-2")
	if err != nil || owner != "" || len(got) != 0 {
		t.Fatalf("anonymous = (%q, %+v, %v)", owner, got, err)
	}
}

type liveFakePlayer struct {
	mu           sync.Mutex
	startOpts    []media.StartOptions
	closedSinks  []string
	pauseCalls   atomic.Int32
	resumeCalls  atomic.Int32
	seekCalls    atomic.Int32
	failResume   atomic.Bool
	lastSeekMs   atomic.Int64
	currentPosMs atomic.Int64
}

func (p *liveFakePlayer) Start(
	parentCtx context.Context,
	sinkName string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*media.PlaybackHandle, error) {
	return p.StartWithOptions(parentCtx, media.StartOptions{
		SinkName:      sinkName,
		TrackURL:      trackURL,
		InitialVolume: initialVolume,
	}, onFinish)
}

func (p *liveFakePlayer) StartWithOptions(
	_ context.Context,
	opts media.StartOptions,
	_ func(naturalEOF bool, err error),
) (*media.PlaybackHandle, error) {
	p.mu.Lock()
	p.startOpts = append(p.startOpts, opts)
	p.mu.Unlock()

	if opts.OnDuration != nil {
		opts.OnDuration(180000)
	}

	done := make(chan struct{})
	var closeOnce sync.Once
	cancel := func() { closeOnce.Do(func() { close(done) }) }

	return media.NewLivePlaybackHandle(
		cancel,
		done,
		opts.InitialVolume,
		opts.StartPosMs,
		nil,
		func(context.Context) (int64, error) {
			p.pauseCalls.Add(1)
			return p.currentPosMs.Load(), nil
		},
		func(context.Context) error {
			p.resumeCalls.Add(1)
			if p.failResume.Load() {
				return errors.New("chrome died while paused")
			}
			return nil
		},
		func(_ context.Context, posMs int64) error {
			p.seekCalls.Add(1)
			p.lastSeekMs.Store(posMs)
			p.currentPosMs.Store(posMs)
			return nil
		},
	), nil
}

func (p *liveFakePlayer) CloseSink(sinkName string) {
	p.mu.Lock()
	p.closedSinks = append(p.closedSinks, sinkName)
	p.mu.Unlock()
}

type userAwareFakeResolver struct {
	mu          sync.Mutex
	seenUserIDs [][]string
	track       media.ResolvedTrack
}

func (r *userAwareFakeResolver) Resolve(_ context.Context, _ string, _ media.Source) (*media.ResolvedTrack, error) {
	cp := r.track
	return &cp, nil
}

func (r *userAwareFakeResolver) ResolveInput(_ context.Context, _ string, _ int) ([]media.ResolvedTrack, bool, error) {
	return []media.ResolvedTrack{r.track}, false, nil
}

func (r *userAwareFakeResolver) ResolveInputForUser(_ context.Context, _ string, _ int, cookieUserIDs ...string) ([]media.ResolvedTrack, bool, error) {
	r.mu.Lock()
	r.seenUserIDs = append(r.seenUserIDs, append([]string(nil), cookieUserIDs...))
	r.mu.Unlock()
	return []media.ResolvedTrack{r.track}, false, nil
}

func (r *userAwareFakeResolver) ResolveStream(_ context.Context, _ string) (string, map[string]string, error) {
	return "", nil, nil
}

func (r *userAwareFakeResolver) ResolveStreamForUser(_ context.Context, _ string, cookieUserIDs ...string) (string, map[string]string, error) {
	r.mu.Lock()
	r.seenUserIDs = append(r.seenUserIDs, append([]string(nil), cookieUserIDs...))
	r.mu.Unlock()
	return "", nil, nil
}

func TestQueueCoordinator_LiveControlsCookieUserPriorityAndCloseSink(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatalf("state.Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{sinkName: "mb_g1_test"}
	res := &userAwareFakeResolver{
		track: media.ResolvedTrack{
			Source:     media.SourceYouTube,
			URL:        "https://www.youtube.com/watch?v=aCz8mXA524o",
			Title:      "Test Track",
			Artist:     "Test Artist",
			DurationMs: 0, // backfilled by OnDuration
		},
	}
	player := &liveFakePlayer{}
	player.currentPosMs.Store(45000)

	qc := newQueueCoordinator("g1", 80, st, sp, res, player, nil)
	qc.SetHostUserID("host-user")

	ctx := context.Background()
	addRes, err := qc.Enqueue(ctx, "https://www.youtube.com/watch?v=aCz8mXA524o", "req-user", false)
	if err != nil || !addRes.StartedNow {
		t.Fatalf("Enqueue = (%+v, %v)", addRes, err)
	}

	// Verify cookie user IDs passed in [requester, host] order to both resolver and player.
	res.mu.Lock()
	gotResUsers := res.seenUserIDs
	res.mu.Unlock()
	if len(gotResUsers) != 1 || !slices.Equal(gotResUsers[0], []string{"req-user", "host-user"}) {
		t.Fatalf("resolver cookieUserIDs = %v, want [[req-user host-user]]", gotResUsers)
	}
	player.mu.Lock()
	if len(player.startOpts) != 1 || !slices.Equal(player.startOpts[0].CookieUserIDs, []string{"req-user", "host-user"}) {
		t.Fatalf("player StartOptions = %+v", player.startOpts)
	}
	player.mu.Unlock()

	// Verify OnDuration backfilled DurationMs.
	extSt := qc.ExternalStatus()
	if extSt == nil || extSt.Item.DurationMs != 180000 {
		t.Fatalf("expected DurationMs backfilled to 180000, got %+v", extSt)
	}

	// Live Pause / Seek / Resume do NOT restart StartWithOptions!
	if _, err := qc.Pause(ctx); err != nil {
		t.Fatalf("Pause error: %v", err)
	}
	if _, err := qc.Seek(ctx, 60000); err != nil {
		t.Fatalf("Seek(paused) error: %v", err)
	}
	if _, err := qc.Resume(ctx); err != nil {
		t.Fatalf("Resume error: %v", err)
	}
	if _, err := qc.Seek(ctx, 90000); err != nil {
		t.Fatalf("Seek(playing) error: %v", err)
	}

	player.mu.Lock()
	startsAfterLive := len(player.startOpts)
	player.mu.Unlock()
	if startsAfterLive != 1 {
		t.Fatalf("expected live Pause/Seek/Resume to avoid restart, StartWithOptions count = %d", startsAfterLive)
	}
	if player.pauseCalls.Load() != 1 || player.resumeCalls.Load() != 1 || player.seekCalls.Load() != 2 {
		t.Fatalf("live counts pause=%d resume=%d seek=%d", player.pauseCalls.Load(), player.resumeCalls.Load(), player.seekCalls.Load())
	}

	// If live Resume fails (e.g. Chrome crashed while paused), fallback restarts cleanly!
	if _, err := qc.Pause(ctx); err != nil {
		t.Fatalf("Pause #2 error: %v", err)
	}
	player.failResume.Store(true)
	if _, err := qc.Resume(ctx); err != nil {
		t.Fatalf("Resume fallback error: %v", err)
	}
	player.mu.Lock()
	startsAfterFallback := len(player.startOpts)
	player.mu.Unlock()
	if startsAfterFallback != 2 {
		t.Fatalf("expected restart fallback when live resume fails, StartWithOptions count = %d", startsAfterFallback)
	}

	// Closing coordinator closes the guild's YouTube Chrome sink.
	qc.Close()
	player.mu.Lock()
	closedSinks := append([]string(nil), player.closedSinks...)
	player.mu.Unlock()
	if !slices.Equal(closedSinks, []string{"mb_g1_test"}) {
		t.Fatalf("CloseSink calls = %v, want [mb_g1_test]", closedSinks)
	}
}

func TestSlashCommandsIncludeYouTubeLinkCommands(t *testing.T) {
	cmds := slashCommands()
	var foundYTLink, foundYTUnlink, hasCookiesAttachment bool
	for _, c := range cmds {
		sc, ok := c.(discord.SlashCommandCreate)
		if !ok {
			continue
		}
		switch sc.Name {
		case "ytlink":
			foundYTLink = true
			for _, opt := range sc.Options {
				if att, ok := opt.(discord.ApplicationCommandOptionAttachment); ok && att.Name == "cookies_file" {
					hasCookiesAttachment = true
				}
			}
		case "ytunlink":
			foundYTUnlink = true
		}
	}
	if !foundYTLink || !hasCookiesAttachment || !foundYTUnlink {
		t.Fatalf("missing YouTube link slash commands: ytlink=%v cookies_file=%v ytunlink=%v", foundYTLink, hasCookiesAttachment, foundYTUnlink)
	}
}
