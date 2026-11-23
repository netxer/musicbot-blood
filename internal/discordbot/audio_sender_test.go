package discordbot

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
)

// Compile-time check that newMonotonicAudioSender matches disgo's AudioSenderCreateFunc.
var _ voice.AudioSenderCreateFunc = newMonotonicAudioSender

type writtenPacket struct {
	data []byte
	at   time.Time
}

type fakeVoiceOutput struct {
	ready    atomic.Bool
	writeErr atomic.Pointer[error]

	mu       sync.Mutex
	packets  []writtenPacket
	speaking []voice.SpeakingFlags
}

func newFakeVoiceOutput(ready bool) *fakeVoiceOutput {
	f := &fakeVoiceOutput{}
	f.ready.Store(ready)
	return f
}

func (f *fakeVoiceOutput) daveReady() bool {
	return f.ready.Load()
}

func (f *fakeVoiceOutput) setSpeaking(_ context.Context, flags voice.SpeakingFlags) error {
	f.mu.Lock()
	f.speaking = append(f.speaking, flags)
	f.mu.Unlock()
	return nil
}

func (f *fakeVoiceOutput) writeOpus(frame []byte) (int, error) {
	if ep := f.writeErr.Load(); ep != nil {
		return 0, *ep
	}
	cp := append([]byte(nil), frame...)
	f.mu.Lock()
	f.packets = append(f.packets, writtenPacket{data: cp, at: time.Now()})
	f.mu.Unlock()
	return len(cp), nil
}

func (f *fakeVoiceOutput) snapshot() ([]writtenPacket, []voice.SpeakingFlags) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pkts := append([]writtenPacket(nil), f.packets...)
	spk := append([]voice.SpeakingFlags(nil), f.speaking...)
	return pkts, spk
}

type scriptedResponse struct {
	frame  []byte
	active bool
	err    error
}

type scriptedStatefulProvider struct {
	mu        sync.Mutex
	responses []scriptedResponse
	fallback  scriptedResponse
	calls     atomic.Int64
	closed    atomic.Bool
}

func (p *scriptedStatefulProvider) ProvideOpusFrame() ([]byte, error) {
	f, _, err := p.ProvideOpusFrameState()
	return f, err
}

func (p *scriptedStatefulProvider) ProvideOpusFrameState() ([]byte, bool, error) {
	p.calls.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.responses) > 0 {
		r := p.responses[0]
		p.responses = p.responses[1:]
		return r.frame, r.active, r.err
	}
	return p.fallback.frame, p.fallback.active, p.fallback.err
}

func (p *scriptedStatefulProvider) Close() {
	p.closed.Store(true)
}

type plainProvider struct {
	mu        sync.Mutex
	responses [][]byte
	closed    atomic.Bool
}

func (p *plainProvider) ProvideOpusFrame() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.responses) == 0 {
		return nil, nil
	}
	f := p.responses[0]
	p.responses = p.responses[1:]
	return f, nil
}

func (p *plainProvider) Close() {
	p.closed.Store(true)
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

func TestMonotonicAudioSender_WaitsForDAVEReady(t *testing.T) {
	out := newFakeVoiceOutput(false)
	prov := &scriptedStatefulProvider{
		responses: []scriptedResponse{
			{frame: []byte{0xAA, 0x01}, active: true},
		},
		fallback: scriptedResponse{frame: nil, active: false},
	}

	sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, 5*time.Millisecond)
	sender.Open()
	defer func() {
		sender.Close()
		<-sender.done
	}()

	time.Sleep(25 * time.Millisecond)
	if calls := prov.calls.Load(); calls != 0 {
		t.Fatalf("expected 0 provider polls while DAVE not ready, got %d", calls)
	}
	pkts, spk := out.snapshot()
	if len(pkts) != 0 || len(spk) != 0 {
		t.Fatalf("expected no UDP/speaking traffic while DAVE not ready, got pkts=%d spk=%d", len(pkts), len(spk))
	}

	// Flip DAVE ready and verify audio frame is transmitted.
	out.ready.Store(true)
	waitUntil(t, 500*time.Millisecond, func() bool {
		return sender.sentFrames.Load() >= 1
	})
}

func TestMonotonicAudioSender_PhaseLocksRTPClockWithSilenceOnActiveUnderrun(t *testing.T) {
	t.Run("transient stutter over 1s (65 ticks) keeps speaking active and emits phase-lock silence", func(t *testing.T) {
		out := newFakeVoiceOutput(true)

		const stutterTicks = 65 // 1.3s stutter+rebuffer window (> old 50-tick cap, < maxActiveUnderrunTicks = 150)
		var script []scriptedResponse
		// 5 active audio frames
		for i := range 5 {
			script = append(script, scriptedResponse{frame: []byte{0x10, byte(i)}, active: true})
		}
		// 65 transient active underruns (must emit SilenceAudioFrame per tick without clearing speaking!)
		for range stutterTicks {
			script = append(script, scriptedResponse{frame: nil, active: true})
		}
		// 5 more active audio frames
		for i := range 5 {
			script = append(script, scriptedResponse{frame: []byte{0x20, byte(i)}, active: true})
		}
		// Then genuine idle silence via fallback (nil, active=false).

		prov := &scriptedStatefulProvider{
			responses: script,
			fallback:  scriptedResponse{frame: nil, active: false},
		}

		sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, 2*time.Millisecond)
		sender.Open()

		// Wait until all 10 audio frames + 65 phase-lock silence + 5 trailing silence frames + SpeakingFlagNone complete.
		waitUntil(t, 2*time.Second, func() bool {
			_, spk := out.snapshot()
			return len(spk) >= 2
		})
		// Let a few extra idle ticks run to verify no extra silence frames or speaking calls occur.
		time.Sleep(20 * time.Millisecond)
		sender.Close()
		<-sender.done

		pkts, spk := out.snapshot()

		if len(spk) != 2 || spk[0] != voice.SpeakingFlagMicrophone || spk[1] != voice.SpeakingFlagNone {
			t.Fatalf("speaking transitions = %v, want [Microphone, None]", spk)
		}

		// Expected exact packet sequence: 5 audio + 65 phase-lock silence + 5 audio + 5 trailing silence = 80 packets.
		wantTotal := 5 + stutterTicks + 5 + silenceFramesToSend
		if len(pkts) != wantTotal {
			t.Fatalf("total UDP packets = %d, want %d", len(pkts), wantTotal)
		}
		for i := range 5 {
			want := []byte{0x10, byte(i)}
			if !bytes.Equal(pkts[i].data, want) {
				t.Fatalf("packet %d = %x, want %x", i, pkts[i].data, want)
			}
		}
		for i := range stutterTicks {
			if !bytes.Equal(pkts[5+i].data, voice.SilenceAudioFrame) {
				t.Fatalf("phase-lock silence packet %d = %x, want SilenceAudioFrame", i, pkts[5+i].data)
			}
		}
		for i := range 5 {
			want := []byte{0x20, byte(i)}
			if !bytes.Equal(pkts[5+stutterTicks+i].data, want) {
				t.Fatalf("packet %d = %x, want %x", 5+stutterTicks+i, pkts[5+stutterTicks+i].data, want)
			}
		}
		for i := range silenceFramesToSend {
			if !bytes.Equal(pkts[5+stutterTicks+5+i].data, voice.SilenceAudioFrame) {
				t.Fatalf("trailing silence packet %d = %x, want SilenceAudioFrame", i, pkts[5+stutterTicks+5+i].data)
			}
		}
		if skips := sender.underrunSkips.Load(); skips != stutterTicks {
			t.Fatalf("underrunSkips = %d, want %d", skips, stutterTicks)
		}
		if sil := sender.sentSilence.Load(); sil != stutterTicks+silenceFramesToSend {
			t.Fatalf("sentSilence = %d, want %d", sil, stutterTicks+silenceFramesToSend)
		}
	})

	t.Run("sustained stall past maxActiveUnderrunTicks transitions to SpeakingFlagNone cleanly", func(t *testing.T) {
		out := newFakeVoiceOutput(true)

		var script []scriptedResponse
		script = append(script, scriptedResponse{frame: []byte{0x10}, active: true})
		// Sustained active stall of 160 ticks (> maxActiveUnderrunTicks = 150):
		// ticks 1..149 emit phase-lock silence; ticks 150..154 emit 5 trailing silence frames; tick 155 sends SpeakingFlagNone.
		for range maxActiveUnderrunTicks + 10 {
			script = append(script, scriptedResponse{frame: nil, active: true})
		}
		// Resume after stall ends: must re-assert SpeakingFlagMicrophone and keep full 5 trailing silence frames at EOF.
		script = append(script, scriptedResponse{frame: []byte{0x20}, active: true})

		prov := &scriptedStatefulProvider{
			responses: script,
			fallback:  scriptedResponse{frame: nil, active: false, err: io.EOF},
		}

		sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, 2*time.Millisecond)
		sender.Open()

		select {
		case <-sender.done:
		case <-time.After(2 * time.Second):
			sender.Close()
			t.Fatal("sender did not finish sustained stall test in time")
		}

		pkts, spk := out.snapshot()
		wantSpk := []voice.SpeakingFlags{
			voice.SpeakingFlagMicrophone,
			voice.SpeakingFlagNone,
			voice.SpeakingFlagMicrophone,
			voice.SpeakingFlagNone,
		}
		if len(spk) != len(wantSpk) {
			t.Fatalf("speaking transitions = %v, want %v", spk, wantSpk)
		}
		for i := range wantSpk {
			if spk[i] != wantSpk[i] {
				t.Fatalf("speaking[%d] = %v, want %v (all=%v)", i, spk[i], wantSpk[i], spk)
			}
		}

		// 1 audio + 149 phase-lock silence + 5 trailing silence + 1 audio + 5 trailing silence = 161 packets.
		wantTotal := 1 + (maxActiveUnderrunTicks - 1) + silenceFramesToSend + 1 + silenceFramesToSend
		if len(pkts) != wantTotal {
			t.Fatalf("total UDP packets = %d, want %d", len(pkts), wantTotal)
		}
		if skips := sender.underrunSkips.Load(); skips != maxActiveUnderrunTicks-1 {
			t.Fatalf("underrunSkips = %d, want %d", skips, maxActiveUnderrunTicks-1)
		}
	})
}

func TestMonotonicAudioSender_MonotonicPacingCadence(t *testing.T) {
	out := newFakeVoiceOutput(true)

	const numFrames = 10
	script := make([]scriptedResponse, numFrames)
	for i := range numFrames {
		script[i] = scriptedResponse{frame: []byte{0xCC, byte(i)}, active: true}
	}
	prov := &scriptedStatefulProvider{
		responses: script,
		fallback:  scriptedResponse{frame: nil, active: false, err: io.EOF},
	}

	sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, opusFrameInterval)
	sender.Open()

	waitUntil(t, 2*time.Second, func() bool {
		return sender.sentFrames.Load() >= numFrames
	})
	sender.Close()
	<-sender.done

	pkts, _ := out.snapshot()
	if len(pkts) < numFrames {
		t.Fatalf("got %d packets, want at least %d", len(pkts), numFrames)
	}

	// Span across 9 intervals of 20ms = 180ms nominal (allow generous Windows timer jitter bounds).
	span := pkts[numFrames-1].at.Sub(pkts[0].at)
	minExpected := time.Duration(numFrames-1)*opusFrameInterval - 25*time.Millisecond
	maxExpected := time.Duration(numFrames-1)*opusFrameInterval + 100*time.Millisecond
	if span < minExpected || span > maxExpected {
		t.Fatalf("10-frame monotonic pacing span = %v, want in [%v, %v]", span, minExpected, maxExpected)
	}
}

type stallingStatefulProvider struct {
	calls     atomic.Int64
	stallCall int64
	stallFor  time.Duration
	total     int64
	closed    atomic.Bool
}

func (p *stallingStatefulProvider) ProvideOpusFrame() ([]byte, error) {
	f, _, err := p.ProvideOpusFrameState()
	return f, err
}

func (p *stallingStatefulProvider) ProvideOpusFrameState() ([]byte, bool, error) {
	n := p.calls.Add(1)
	if n == p.stallCall {
		time.Sleep(p.stallFor)
	}
	if n > p.total {
		return nil, false, io.EOF
	}
	return []byte{0xDD, byte(n)}, true, nil
}

func (p *stallingStatefulProvider) Close() {
	p.closed.Store(true)
}

func TestMonotonicAudioSender_NoBurstAfterStall(t *testing.T) {
	out := newFakeVoiceOutput(true)
	prov := &stallingStatefulProvider{
		stallCall: 3,
		stallFor:  70 * time.Millisecond,
		total:     8,
	}

	sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, opusFrameInterval)
	sender.Open()

	select {
	case <-sender.done:
	case <-time.After(2 * time.Second):
		sender.Close()
		t.Fatal("sender did not finish stalling test in time")
	}

	pkts, _ := out.snapshot()
	if len(pkts) < 8 {
		t.Fatalf("got %d packets, want at least 8 audio frames", len(pkts))
	}
	for i := 3; i < 8; i++ {
		gap := pkts[i].at.Sub(pkts[i-1].at)
		if gap < 14*time.Millisecond {
			t.Fatalf("post-stall packet gap[%d->%d] = %v, want >= 14ms (burst detected!)", i-1, i, gap)
		}
	}

	st := sender.Stats()
	if st.FramesSent != 8 {
		t.Fatalf("FramesSent = %d, want 8", st.FramesSent)
	}
	if st.MinSendGapMs < 14 {
		t.Fatalf("MinSendGapMs = %d, want >= 14ms", st.MinSendGapMs)
	}
	if st.MaxSendGapMs < 60 {
		t.Fatalf("MaxSendGapMs = %d, want >= 60ms reflecting the stall", st.MaxSendGapMs)
	}

	sender.ResetIntervalStats()
	rst := sender.Stats()
	if rst.MinSendGapMs != 0 || rst.MaxSendGapMs != 0 {
		t.Fatalf("expected ResetIntervalStats to clear gaps, got %+v", rst)
	}
}

func TestMonotonicAudioSender_EOFAndNetworkErrorCloseCleanly(t *testing.T) {
	t.Run("EOF exits after 5 silence frames and SpeakingFlagNone", func(t *testing.T) {
		out := newFakeVoiceOutput(true)
		prov := &scriptedStatefulProvider{
			responses: []scriptedResponse{
				{frame: []byte{0x01}, active: true},
				{frame: []byte{0x02}, active: true},
			},
			fallback: scriptedResponse{frame: nil, active: false, err: io.EOF},
		}

		sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, 5*time.Millisecond)
		sender.Open()

		select {
		case <-sender.done:
		case <-time.After(time.Second):
			sender.Close()
			t.Fatal("sender did not exit cleanly after io.EOF and trailing silence")
		}

		if !prov.closed.Load() {
			t.Fatal("expected provider.Close() to be called on shutdown")
		}
		pkts, spk := out.snapshot()
		if len(pkts) != 7 { // 2 audio + 5 silence
			t.Fatalf("packets = %d, want 7", len(pkts))
		}
		if len(spk) != 2 || spk[0] != voice.SpeakingFlagMicrophone || spk[1] != voice.SpeakingFlagNone {
			t.Fatalf("speaking = %v, want [Microphone, None]", spk)
		}
	})

	t.Run("net.ErrClosed terminates sender immediately", func(t *testing.T) {
		out := newFakeVoiceOutput(true)
		errClosed := net.ErrClosed
		out.writeErr.Store(&errClosed)

		prov := &scriptedStatefulProvider{
			fallback: scriptedResponse{frame: []byte{0xFF}, active: true},
		}

		sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, 5*time.Millisecond)
		sender.Open()

		select {
		case <-sender.done:
		case <-time.After(500 * time.Millisecond):
			sender.Close()
			t.Fatal("sender did not terminate on net.ErrClosed")
		}
		if !prov.closed.Load() {
			t.Fatal("expected provider.Close() on net.ErrClosed")
		}
	})
}

func TestMonotonicAudioSender_PlainProviderCompatibility(t *testing.T) {
	out := newFakeVoiceOutput(true)
	prov := &plainProvider{
		responses: [][]byte{{0xAA}, {0xBB}},
	}

	sender := newMonotonicAudioSenderWithOutput(slog.New(slog.DiscardHandler), prov, out, 5*time.Millisecond)
	sender.Open()

	waitUntil(t, time.Second, func() bool {
		_, spk := out.snapshot()
		return len(spk) >= 2
	})
	sender.Close()
	<-sender.done

	pkts, spk := out.snapshot()
	if len(pkts) != 7 { // 2 audio + 5 silence
		t.Fatalf("packets = %d, want 7", len(pkts))
	}
	if len(spk) != 2 || spk[0] != voice.SpeakingFlagMicrophone || spk[1] != voice.SpeakingFlagNone {
		t.Fatalf("speaking = %v, want [Microphone, None]", spk)
	}
}
