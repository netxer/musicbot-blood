//go:build !windows

package spotify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	devicespb "github.com/devgianlu/go-librespot/proto/spotify/connectstate/devices"
	"github.com/devgianlu/go-librespot/session"
	"github.com/disgoorg/disgo/voice"

	"musicbot/internal/audio"
	"musicbot/internal/config"
)

const (
	linkFlowTimeout      = 15 * time.Minute
	linkPromptWaitWindow = 15 * time.Second
	sessionStartTimeout  = 15 * time.Second
	sessionStopTimeout   = 3 * time.Second
)

type pendingLink struct {
	cancel      context.CancelFunc
	prompt      atomic.Pointer[AuthPrompt]
	promptReady chan struct{}
	promptOnce  sync.Once
	done        chan struct{}

	mu       sync.Mutex
	username string
	err      error
}

func (p *pendingLink) setResult(username string, err error) {
	p.mu.Lock()
	p.username = username
	p.err = err
	p.mu.Unlock()
}

func (p *pendingLink) result() (string, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.username, p.err
}

// ManagerImpl manages per-user Spotify credentials and on-demand streaming sessions.
type ManagerImpl struct {
	cfg        *config.Config
	log        *slog.Logger
	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu      sync.Mutex
	pending map[string]*pendingLink
}

// NewManager creates a per-user Spotify Manager.
func NewManager(cfg *config.Config, log *slog.Logger) Manager {
	if log == nil {
		log = slog.Default()
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &ManagerImpl{
		cfg:        cfg,
		log:        log.With("component", "spotify-manager"),
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		pending:    make(map[string]*pendingLink),
	}
}

// LinkStatus returns whether the Discord user has linked Spotify credentials or an active /link flow.
func (m *ManagerImpl) LinkStatus(userID string) (LinkStatus, error) {
	st, err := readLinkStatusFromDisk(m.cfg.DataDir, userID)
	if err != nil {
		return LinkStatus{}, err
	}

	m.mu.Lock()
	_, isPending := m.pending[userID]
	m.mu.Unlock()

	st.Pending = isPending
	return st, nil
}

// StartLink starts (or reuses) a per-user Spotify Device Authorization pairing flow.
func (m *ManagerImpl) StartLink(ctx context.Context, userID string) (*LinkResult, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}

	st, err := readLinkStatusFromDisk(m.cfg.DataDir, userID)
	if err != nil {
		return nil, err
	}
	if st.Linked {
		return nil, ErrAlreadyLinked
	}

	m.mu.Lock()
	existing := m.pending[userID]
	if existing != nil {
		pr := existing.prompt.Load()
		if pr != nil && time.Now().After(pr.ExpiresAt) {
			existing.cancel()
			m.mu.Unlock()
			select {
			case <-existing.done:
			case <-time.After(2 * time.Second):
			}
			m.mu.Lock()
			existing = m.pending[userID]
		}
	}

	p := existing
	if p == nil {
		if err := os.MkdirAll(userDir(m.cfg.DataDir, userID), 0o700); err != nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("create user state dir: %w", err)
		}

		store := NewFileStateStore(userStatePath(m.cfg.DataDir, userID))
		appState, err := store.Load()
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		if appState.DeviceId == "" {
			deviceBytes := make([]byte, 20)
			if _, err := rand.Read(deviceBytes); err != nil {
				m.mu.Unlock()
				return nil, fmt.Errorf("generate spotify device id: %w", err)
			}
			appState.DeviceId = hex.EncodeToString(deviceBytes)
		}

		linkCtx, cancel := context.WithTimeout(m.rootCtx, linkFlowTimeout)
		p = &pendingLink{
			cancel:      cancel,
			promptReady: make(chan struct{}),
			done:        make(chan struct{}),
		}
		m.pending[userID] = p

		userLog := m.log.With("discord_user_id", userID)
		devType := parseDeviceType(m.cfg.SpotifyDeviceType)

		go func(link *pendingLink) {
			defer cancel()
			defer close(link.done)
			defer func() {
				m.mu.Lock()
				if m.pending[userID] == link {
					delete(m.pending, userID)
				}
				m.mu.Unlock()
			}()

			sess, err := session.NewSessionFromOptions(linkCtx, &session.Options{
				Log:        NewSlogAdapter(userLog),
				DeviceType: devType,
				DeviceId:   appState.DeviceId,
				StateStore: store,
				Credentials: session.DeviceAuthCredentials{
					OnCode: func(code *session.DeviceAuthCode) {
						if code == nil {
							return
						}
						link.prompt.Store(&AuthPrompt{
							URL:       code.VerificationUrl,
							Code:      code.UserCode,
							ExpiresAt: code.ExpiresAt,
						})
						link.promptOnce.Do(func() { close(link.promptReady) })
					},
				},
			})
			if err != nil {
				link.setResult("", err)
				return
			}

			username := sess.Username()
			appState.Credentials.Username = username
			appState.Credentials.Data = sess.StoredCredentials()
			sess.Close()

			if saveErr := store.Save(appState); saveErr != nil {
				link.setResult("", saveErr)
				return
			}

			userLog.Info("linked personal Spotify account", slog.String("spotify_user", username))
			link.setResult(username, nil)
		}(p)
	}
	m.mu.Unlock()

	timer := time.NewTimer(linkPromptWaitWindow)
	defer timer.Stop()

	select {
	case <-p.promptReady:
		return &LinkResult{
			Prompt: p.prompt.Load(),
			Done:   p.done,
			Result: p.result,
		}, nil
	case <-p.done:
		username, resErr := p.result()
		if resErr != nil {
			return nil, resErr
		}
		return &LinkResult{
			Prompt: p.prompt.Load(),
			Done:   p.done,
			Result: func() (string, error) { return username, nil },
		}, nil
	case <-timer.C:
		p.cancel()
		return nil, fmt.Errorf("timed out requesting Spotify pairing link")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Unlink cancels any pending pairing and deletes saved credentials/cache for the user.
func (m *ManagerImpl) Unlink(userID string) error {
	if err := validateUserID(userID); err != nil {
		return err
	}

	m.mu.Lock()
	p := m.pending[userID]
	m.mu.Unlock()
	if p != nil {
		p.cancel()
		select {
		case <-p.done:
		case <-time.After(sessionStopTimeout):
		}
	}

	return deleteUserData(m.cfg.DataDir, userID)
}

// StartSession launches an on-demand Spotify Connect receiver + FIFO Opus pipeline for one guild session.
func (m *ManagerImpl) StartSession(ctx context.Context, userID, sessionKey string) (Session, error) {
	st, err := readLinkStatusFromDisk(m.cfg.DataDir, userID)
	if err != nil {
		return nil, err
	}
	if !st.Linked {
		return nil, ErrNotLinked
	}

	userLog := m.log.With("discord_user_id", userID, "session_key", sessionKey)
	fifoPath := filepath.Join(
		m.cfg.AudioPipeDir,
		fmt.Sprintf("musicbot-%s-%s-%d.fifo", sanitizeKey(sessionKey), userID, time.Now().UnixNano()),
	)

	pipeline, err := audio.NewPipeline(fifoPath, userLog)
	if err != nil {
		return nil, err
	}

	svc, err := newUserService(
		m.cfg,
		userStatePath(m.cfg.DataDir, userID),
		userCacheDir(m.cfg.DataDir, userID),
		fifoPath,
		userLog,
	)
	if err != nil {
		_ = pipeline.Close()
		return nil, err
	}

	runCtx, runCancel := context.WithCancel(m.rootCtx)
	errCh := make(chan error, 1)
	go func() {
		errCh <- svc.Run(runCtx)
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, sessionStartTimeout)
	defer waitCancel()

	select {
	case <-svc.Ready():
		return &activeSession{
			svc:       svc,
			pipeline:  pipeline,
			runCancel: runCancel,
			errCh:     errCh,
			log:       userLog,
		}, nil
	case <-svc.AuthRequired():
		runCancel()
		select {
		case <-errCh:
		case <-time.After(sessionStopTimeout):
		}
		_ = pipeline.Close()
		return nil, ErrAuthExpired
	case runErr := <-errCh:
		runCancel()
		_ = pipeline.Close()
		if runErr == nil {
			runErr = fmt.Errorf("spotify session exited before becoming ready")
		}
		return nil, runErr
	case <-waitCtx.Done():
		runCancel()
		select {
		case <-errCh:
		case <-time.After(sessionStopTimeout):
		}
		_ = pipeline.Close()
		return nil, waitCtx.Err()
	}
}

// Close stops all pending pairing flows. Active sessions should be closed via Session.Close.
func (m *ManagerImpl) Close() error {
	m.rootCancel()
	return nil
}

type activeSession struct {
	svc       *Service
	pipeline  *audio.Pipeline
	runCancel context.CancelFunc
	errCh     <-chan error
	log       *slog.Logger
	closeOnce sync.Once
}

func (s *activeSession) Status(ctx context.Context) (*Status, error) {
	return s.svc.Status(ctx)
}

func (s *activeSession) AuthPrompt() *AuthPrompt {
	return s.svc.AuthPrompt()
}

func (s *activeSession) Pause(ctx context.Context) error {
	return s.svc.Pause(ctx)
}

func (s *activeSession) Resume(ctx context.Context) error {
	return s.svc.Resume(ctx)
}

func (s *activeSession) SetVolume(ctx context.Context, percent int) error {
	return s.svc.SetVolume(ctx, percent)
}

func (s *activeSession) DeviceName() string {
	return s.svc.DeviceName()
}

func (s *activeSession) NewFrameProvider() voice.OpusFrameProvider {
	return s.pipeline.NewFrameProvider()
}

func (s *activeSession) Close(ctx context.Context) error {
	var closeErr error
	s.closeOnce.Do(func() {
		pauseCtx, cancel := context.WithTimeout(ctx, sessionStopTimeout)
		_ = s.svc.Pause(pauseCtx)
		cancel()

		s.runCancel()
		select {
		case err := <-s.errCh:
			if err != nil {
				s.log.Debug("spotify session stopped", slog.Any("err", err))
			}
		case <-time.After(sessionStopTimeout):
			s.log.Warn("timed out waiting for spotify session shutdown")
		}

		if err := s.pipeline.Close(); err != nil {
			closeErr = err
		}
	})
	return closeErr
}

func parseDeviceType(val string) devicespb.DeviceType {
	if enumVal, ok := devicespb.DeviceType_value[strings.ToUpper(strings.TrimSpace(val))]; ok {
		return devicespb.DeviceType(enumVal)
	}
	return devicespb.DeviceType_SPEAKER
}

func sanitizeKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "guild"
	}
	return b.String()
}
