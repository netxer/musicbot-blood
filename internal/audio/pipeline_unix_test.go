//go:build !windows

package audio

import (
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func openTestFIFOWriter(t *testing.T, path string) *os.File {
	t.Helper()

	w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open fifo writer %q: %v", path, err)
	}
	if err := syscall.SetNonblock(int(w.Fd()), false); err != nil {
		_ = w.Close()
		t.Fatalf("set blocking mode on fifo writer: %v", err)
	}
	return w
}

func readOpusPacketWithin(t *testing.T, provide func() ([]byte, error), timeout time.Duration) []byte {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pkt, err := provide()
		if err != nil {
			t.Fatalf("ProvideOpusFrame error: %v", err)
		}
		if len(pkt) > 0 {
			return pkt
		}
	}
	t.Fatal("timed out waiting for non-empty Opus packet")
	return nil
}

func TestPipeline_RealFIFOAndOpus(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "spotify.fifo")
	p, err := NewPipeline(fifoPath, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}

	fp := p.NewFrameProvider()
	defer fp.Close()

	// Writer 1 mimics go-librespot opening the FIFO non-blocking then setting blocking mode.
	w1 := openTestFIFOWriter(t, fifoPath)
	block := buildTestPCMBlock(2000)
	go func() {
		for range 3 {
			if _, err := w1.Write(block); err != nil {
				return
			}
		}
	}()

	for i := range 3 {
		pkt := readOpusPacketWithin(t, fp.ProvideOpusFrame, time.Second)
		if len(pkt) == 0 {
			t.Fatalf("packet %d unexpectedly empty", i)
		}
	}

	// Closing writer 1 and opening writer 2 must keep the pipeline alive without spurious EOF.
	if err := w1.Close(); err != nil {
		t.Fatalf("close writer 1: %v", err)
	}

	w2 := openTestFIFOWriter(t, fifoPath)
	if _, err := w2.Write(block); err != nil {
		_ = w2.Close()
		t.Fatalf("write writer 2: %v", err)
	}
	pkt := readOpusPacketWithin(t, fp.ProvideOpusFrame, time.Second)
	if len(pkt) == 0 {
		t.Fatal("expected valid Opus packet from second writer")
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("close writer 2: %v", err)
	}

	// Closing the pipeline while idle/blocked on the empty FIFO must unblock promptly.
	done := make(chan error, 1)
	go func() {
		done <- p.Close()
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Pipeline.Close returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Pipeline.Close deadlocked while waiting on empty FIFO")
	}
}
