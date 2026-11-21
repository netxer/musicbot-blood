package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/voice"
)

const (
	frameDuration      = 20 * time.Millisecond
	providerWaitWindow = 15 * time.Millisecond
	maxClockGap        = 60 * time.Millisecond
	frameQueueCap      = 6
	maxOpusPacketBytes = 4000
)

// FrameEncoder encodes 960 stereo frames (1920 int16 samples) of 48 kHz PCM into Opus.
type FrameEncoder interface {
	Encode(pcm []int16, data []byte) (int, error)
}

// Pipeline reads raw 44.1 kHz stereo s16le PCM from a FIFO, paces it in real time,
// resamples to 48 kHz, encodes Opus packets, and serves the active Discord voice provider.
type Pipeline struct {
	reader   io.ReadCloser
	fifoPath string
	encoder  FrameEncoder
	log      *slog.Logger

	framesCh  chan []byte
	nextGen   atomic.Uint64
	activeGen atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closeOnce sync.Once
}

// NewPipeline creates a named FIFO at fifoPath, initializes libopus, and starts reading audio.
func NewPipeline(fifoPath string, log *slog.Logger) (*Pipeline, error) {
	if log == nil {
		log = slog.Default()
	}
	fifoFile, err := openFIFO(fifoPath)
	if err != nil {
		return nil, err
	}
	enc, err := newOpusEncoder()
	if err != nil {
		_ = fifoFile.Close()
		_ = os.Remove(fifoPath)
		return nil, err
	}

	p := newPipelineWithIO(fifoFile, enc, log)
	p.fifoPath = fifoPath
	return p, nil
}

func newPipelineWithIO(r io.ReadCloser, enc FrameEncoder, log *slog.Logger) *Pipeline {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pipeline{
		reader:   r,
		encoder:  enc,
		log:      log,
		framesCh: make(chan []byte, frameQueueCap),
		ctx:      ctx,
		cancel:   cancel,
	}
	p.wg.Add(1)
	go p.readLoop()
	return p
}

// NewFrameProvider returns a fresh OpusFrameProvider attached to this pipeline.
// Any previously issued provider becomes detached from receiving future frames.
func (p *Pipeline) NewFrameProvider() voice.OpusFrameProvider {
	gen := p.nextGen.Add(1)
	p.activeGen.Store(gen)
	p.drainFrames()
	return &frameProvider{
		pipeline: p,
		gen:      gen,
		closed:   make(chan struct{}),
	}
}

// Close stops the audio pipeline, closes its reader, and removes the FIFO if owned.
func (p *Pipeline) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.cancel()
		closeErr = p.reader.Close()
		p.wg.Wait()
		if p.fifoPath != "" {
			if err := os.Remove(p.fifoPath); err != nil && !os.IsNotExist(err) && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

func (p *Pipeline) drainFrames() {
	for {
		select {
		case <-p.framesCh:
		default:
			return
		}
	}
}

func (p *Pipeline) enqueueFrame(frame []byte) {
	select {
	case p.framesCh <- frame:
		return
	default:
	}

	// Queue is full (consumer lagging or temporarily stalled): drop oldest frame to bound latency.
	select {
	case <-p.framesCh:
	default:
	}
	select {
	case p.framesCh <- frame:
	default:
	}
}

func (p *Pipeline) readLoop() {
	defer p.wg.Done()

	resampler := NewResampler()
	pcmBytes := make([]byte, InputBytesPer20ms)
	inPCM := make([]int16, InputSamplesPer20ms)
	outPCM := make([]int16, OutputSamplesPer20ms)
	opusBuf := make([]byte, maxOpusPacketBytes)

	var nextTick time.Time
	sleepTimer := time.NewTimer(frameDuration)
	if !sleepTimer.Stop() {
		select {
		case <-sleepTimer.C:
		default:
		}
	}
	defer sleepTimer.Stop()

	for {
		if _, err := io.ReadFull(p.reader, pcmBytes); err != nil {
			if p.ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
				return
			}
			p.log.Error("audio pipeline read error", slog.Any("err", err))
			return
		}

		now := time.Now()
		if nextTick.IsZero() || now.Sub(nextTick) > maxClockGap {
			resampler.Reset()
			nextTick = now
		}

		if p.activeGen.Load() != 0 {
			for i := range InputSamplesPer20ms {
				inPCM[i] = int16(binary.LittleEndian.Uint16(pcmBytes[i*2:]))
			}
			if err := resampler.Process(inPCM, outPCM); err != nil {
				p.log.Error("audio resample error", slog.Any("err", err))
			} else if n, err := p.encoder.Encode(outPCM, opusBuf); err != nil {
				p.log.Error("opus encode error", slog.Any("err", err))
			} else if n > 0 {
				pkt := make([]byte, n)
				copy(pkt, opusBuf[:n])
				p.enqueueFrame(pkt)
			}
		}

		nextTick = nextTick.Add(frameDuration)
		if wait := time.Until(nextTick); wait > 0 {
			sleepTimer.Reset(wait)
			select {
			case <-p.ctx.Done():
				return
			case <-sleepTimer.C:
			}
		}
	}
}

type frameProvider struct {
	pipeline  *Pipeline
	gen       uint64
	closed    chan struct{}
	closeOnce sync.Once
	timer     *time.Timer
}

func (fp *frameProvider) ProvideOpusFrame() ([]byte, error) {
	select {
	case <-fp.closed:
		return nil, io.EOF
	default:
	}

	if fp.timer == nil {
		fp.timer = time.NewTimer(providerWaitWindow)
	} else {
		if !fp.timer.Stop() {
			select {
			case <-fp.timer.C:
			default:
			}
		}
		fp.timer.Reset(providerWaitWindow)
	}

	select {
	case <-fp.closed:
		return nil, io.EOF
	case frame := <-fp.pipeline.framesCh:
		return frame, nil
	case <-fp.timer.C:
		// Returning nil, nil signals silence to DisGo's audio sender without closing the voice stream.
		return nil, nil
	}
}

func (fp *frameProvider) Close() {
	fp.closeOnce.Do(func() {
		close(fp.closed)
		fp.pipeline.activeGen.CompareAndSwap(fp.gen, 0)
	})
}
