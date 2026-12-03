//go:build !windows

package spotify

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func createNullSink(ctx context.Context, sinkName string) (int, error) {
	cmd := exec.CommandContext(
		ctx,
		"pactl",
		"load-module",
		"module-null-sink",
		"sink_name="+sinkName,
		"rate=48000",
		"channels=2",
		"format=float32le",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("pactl load-module %s: %w (%s)", sinkName, err, strings.TrimSpace(string(out)))
	}
	id, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse pactl module id %q: %w", strings.TrimSpace(string(out)), err)
	}
	return id, nil
}

func unloadModule(ctx context.Context, moduleID int) error {
	if moduleID <= 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "pactl", "unload-module", strconv.Itoa(moduleID))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pactl unload-module %d: %w (%s)", moduleID, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// setSinkSpotifyInputsMute mutes or unmutes only Spotify Chrome's PulseAudio sink-input(s)
// routed to sinkName, guaranteeing Spotify audio cannot bleed over YouTube/SoundCloud playback
// while never muting pacat ("musicbot-ext") or YouTube Chrome ("musicbot.role=youtube").
func setSinkSpotifyInputsMute(ctx context.Context, sinkName string, spotifyPID int, mute bool) error {
	if strings.TrimSpace(sinkName) == "" {
		return nil
	}
	sinksOut, err := exec.CommandContext(ctx, "pactl", "list", "sinks", "short").Output()
	if err != nil {
		return fmt.Errorf("pactl list sinks short: %w", err)
	}
	sinkIdx := ""
	for _, line := range strings.Split(string(sinksOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == sinkName {
			sinkIdx = fields[0]
			break
		}
	}
	if sinkIdx == "" {
		return nil
	}

	inputsOut, err := exec.CommandContext(ctx, "pactl", "list", "sink-inputs").Output()
	if err != nil {
		return fmt.Errorf("pactl list sink-inputs: %w", err)
	}

	muteVal := "0"
	if mute {
		muteVal = "1"
	}

	ids := selectSpotifySinkInputs(string(inputsOut), sinkIdx, spotifyPID, pgidMatchesProcessGroup)
	for _, id := range ids {
		_ = exec.CommandContext(ctx, "pactl", "set-sink-input-mute", id, muteVal).Run()
	}
	return nil
}

func pgidMatchesProcessGroup(procPID, targetPGID int) bool {
	if procPID <= 0 || targetPGID <= 0 {
		return false
	}
	if procPID == targetPGID {
		return true
	}
	pgid, err := syscall.Getpgid(procPID)
	return err == nil && pgid == targetPGID
}

// selectSpotifySinkInputs parses `pactl list sink-inputs` output and returns only the
// sink-input IDs on sinkIdx belonging to Spotify Chrome.
func selectSpotifySinkInputs(
	inputsOut string,
	sinkIdx string,
	spotifyPID int,
	sameGroup func(procPID, targetPGID int) bool,
) []string {
	var (
		ids                         []string
		curID, curSink, curApp      string
		curRole                     string
		curPID                      int
	)
	flush := func() {
		if curID == "" || curSink != sinkIdx {
			return
		}
		if curApp == "musicbot-ext" || curRole == "youtube" {
			return
		}
		if curRole == "spotify" {
			ids = append(ids, curID)
			return
		}
		if curRole == "" {
			if spotifyPID > 0 && sameGroup != nil {
				if sameGroup(curPID, spotifyPID) {
					ids = append(ids, curID)
				}
				return
			}
			// Legacy fallback when no Spotify PID or role metadata is available.
			if spotifyPID <= 0 {
				ids = append(ids, curID)
			}
		}
	}

	for _, rawLine := range strings.Split(inputsOut, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "Sink Input #") {
			flush()
			curID = strings.TrimPrefix(line, "Sink Input #")
			curSink = ""
			curApp = ""
			curRole = ""
			curPID = 0
			continue
		}
		if strings.HasPrefix(line, "Sink:") {
			curSink = strings.TrimSpace(strings.TrimPrefix(line, "Sink:"))
			continue
		}
		if strings.HasPrefix(line, "application.name =") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "application.name ="))
			curApp = strings.Trim(val, `"`)
			continue
		}
		if strings.HasPrefix(line, "musicbot.role =") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "musicbot.role ="))
			curRole = strings.ToLower(strings.Trim(val, `"`))
			continue
		}
		if strings.HasPrefix(line, "application.process.id =") {
			val := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "application.process.id =")), `"`)
			if parsed, err := strconv.Atoi(val); err == nil {
				curPID = parsed
			}
		}
	}
	flush()
	return ids
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type parecCapture struct {
	cmd       *exec.Cmd
	stdout    io.ReadCloser
	stderr    lockedBuffer
	waitDone  chan error
	closeOnce sync.Once
}

func startMonitorCapture(sinkName string) (io.ReadCloser, error) {
	cmd := exec.Command(
		"parec",
		"--raw",
		"--format=float32le",
		"--rate=48000",
		"--channels=2",
		"--latency-msec=150",
		"--process-time-msec=20",
		"--device="+sinkName+".monitor",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("parec stdout pipe: %w", err)
	}
	p := &parecCapture{
		cmd:      cmd,
		stdout:   stdout,
		waitDone: make(chan error, 1),
	}
	cmd.Stderr = &p.stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start parec for %s: %w", sinkName, err)
	}

	go func() {
		p.waitDone <- cmd.Wait()
	}()

	return p, nil
}

func (p *parecCapture) Read(b []byte) (int, error) {
	n, err := p.stdout.Read(b)
	if err != nil && n == 0 {
		if msg := strings.TrimSpace(p.stderr.String()); msg != "" {
			return 0, fmt.Errorf("%w (parec: %s)", err, msg)
		}
	}
	return n, err
}

func (p *parecCapture) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		if p.cmd.Process != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
		}
		closeErr = p.stdout.Close()
		select {
		case <-p.waitDone:
		case <-time.After(1 * time.Second):
			if p.cmd.Process != nil {
				_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			}
			select {
			case <-p.waitDone:
			case <-time.After(500 * time.Millisecond):
			}
		}
	})
	return closeErr
}
