//go:build !windows

package audio

import (
	"encoding/binary"
	"io"
	"log/slog"
	"math"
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

func buildStereoSineFloat32Block48k(frameIdx int) []byte {
	buf := make([]byte, OutputFloat32BytesPer20ms)
	const (
		freqL = 440.0
		freqR = 880.0
		amp   = 0.5
	)
	baseSample := frameIdx * OutputFramesPer20ms
	for i := range OutputFramesPer20ms {
		t := float64(baseSample+i) / float64(OutputSampleRate)
		left := float32(amp * math.Sin(2*math.Pi*freqL*t))
		right := float32(amp * math.Sin(2*math.Pi*freqR*t))
		off := i * Channels * 4
		binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(left))
		binary.LittleEndian.PutUint32(buf[off+4:], math.Float32bits(right))
	}
	return buf
}

func TestPipeline48kFloat32_RealLibopusTOCAndEncoderClose(t *testing.T) {
	pr, pw := io.Pipe()
	p, err := NewPipeline48kFloat32(pr, slog.New(slog.DiscardHandler))
	if err != nil {
		_ = pw.Close()
		t.Fatalf("NewPipeline48kFloat32: %v", err)
	}

	fp := p.NewFrameProvider()
	defer fp.Close()

	const numFrames = 8
	writeErrCh := make(chan error, 1)
	go func() {
		defer pw.Close()
		for i := range numFrames {
			if _, err := pw.Write(buildStereoSineFloat32Block48k(i)); err != nil {
				writeErrCh <- err
				return
			}
		}
		writeErrCh <- nil
	}()

	for i := range numFrames {
		pkt := readOpusPacketWithin(t, fp.ProvideOpusFrame, time.Second)
		if len(pkt) < 4 {
			t.Fatalf("packet %d unexpectedly small: %d bytes", i, len(pkt))
		}
		toc := pkt[0]
		config := toc >> 3
		stereo := (toc & 0x04) != 0
		if config < 28 {
			t.Fatalf("packet %d TOC=0x%02x config=%d, want >= 28 (Fullband CELT-only)", i, toc, config)
		}
		if !stereo {
			t.Fatalf("packet %d TOC=0x%02x stereo bit unset, want stereo", i, toc)
		}
	}

	if err := <-writeErrCh; err != nil {
		t.Fatalf("pipe write: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Pipeline.Close: %v", err)
	}

	// Verify cgoOpusEncoder Close() is idempotent and post-close encodes fail cleanly.
	enc, err := newOpusEncoder()
	if err != nil {
		t.Fatalf("newOpusEncoder: %v", err)
	}
	closer, ok := enc.(io.Closer)
	if !ok {
		t.Fatal("real opus encoder must implement io.Closer")
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("second Close (double-close safety): %v", err)
	}

	pcmFloat := make([]float32, OutputSamplesPer20ms)
	pcmInt := make([]int16, OutputSamplesPer20ms)
	out := make([]byte, maxOpusPacketBytes)
	if _, err := enc.EncodeFloat32(pcmFloat, out); err == nil {
		t.Fatal("expected error from EncodeFloat32 after Close")
	}
	if _, err := enc.Encode(pcmInt, out); err == nil {
		t.Fatal("expected error from Encode after Close")
	}
}
