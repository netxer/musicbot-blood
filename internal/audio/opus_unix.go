//go:build !windows

package audio

/*
#cgo pkg-config: opus
#include <opus.h>

static int opus_enc_set_bitrate(OpusEncoder *st, opus_int32 bitrate) {
	return opus_encoder_ctl(st, OPUS_SET_BITRATE(bitrate));
}

static int opus_enc_set_inband_fec(OpusEncoder *st, opus_int32 fec) {
	return opus_encoder_ctl(st, OPUS_SET_INBAND_FEC(fec));
}

static int opus_enc_set_complexity(OpusEncoder *st, opus_int32 complexity) {
	return opus_encoder_ctl(st, OPUS_SET_COMPLEXITY(complexity));
}

static int opus_enc_set_max_bandwidth(OpusEncoder *st, opus_int32 bw) {
	return opus_encoder_ctl(st, OPUS_SET_MAX_BANDWIDTH(bw));
}

static int opus_enc_set_signal(OpusEncoder *st, opus_int32 signal) {
	return opus_encoder_ctl(st, OPUS_SET_SIGNAL(signal));
}

static int opus_enc_set_packet_loss_perc(OpusEncoder *st, opus_int32 perc) {
	return opus_encoder_ctl(st, OPUS_SET_PACKET_LOSS_PERC(perc));
}

static int opus_enc_set_vbr_constraint(OpusEncoder *st, opus_int32 cvbr) {
	return opus_encoder_ctl(st, OPUS_SET_VBR_CONSTRAINT(cvbr));
}
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"
)

const (
	opusBitrate    = DefaultOpusBitrate
	opusComplexity = 10
)

type cgoOpusEncoder struct {
	mu       sync.Mutex
	ptr      *C.OpusEncoder
	channels int
	bitrate  int
}

func opusErrorString(code C.int) string {
	return C.GoString(C.opus_strerror(code))
}

func newOpusEncoder() (opusEncoder, error) {
	var errCode C.int
	ptr := C.opus_encoder_create(
		C.opus_int32(OutputSampleRate),
		C.int(Channels),
		C.OPUS_APPLICATION_AUDIO,
		&errCode,
	)
	if errCode != C.OPUS_OK || ptr == nil {
		return nil, fmt.Errorf("init opus encoder: %s (%d)", opusErrorString(errCode), int(errCode))
	}

	enc := &cgoOpusEncoder{
		ptr:      ptr,
		channels: Channels,
		bitrate:  opusBitrate,
	}
	runtime.SetFinalizer(enc, func(e *cgoOpusEncoder) {
		_ = e.Close()
	})

	if res := C.opus_enc_set_bitrate(enc.ptr, C.opus_int32(opusBitrate)); res != C.OPUS_OK {
		_ = enc.Close()
		return nil, fmt.Errorf("set opus bitrate: %s (%d)", opusErrorString(res), int(res))
	}
	if res := C.opus_enc_set_vbr_constraint(enc.ptr, 1); res != C.OPUS_OK {
		_ = enc.Close()
		return nil, fmt.Errorf("set opus constrained VBR: %s (%d)", opusErrorString(res), int(res))
	}
	if res := C.opus_enc_set_inband_fec(enc.ptr, 1); res != C.OPUS_OK {
		_ = enc.Close()
		return nil, fmt.Errorf("set opus in-band FEC: %s (%d)", opusErrorString(res), int(res))
	}
	if res := C.opus_enc_set_packet_loss_perc(enc.ptr, 5); res != C.OPUS_OK {
		_ = enc.Close()
		return nil, fmt.Errorf("set opus packet loss perc: %s (%d)", opusErrorString(res), int(res))
	}
	if res := C.opus_enc_set_complexity(enc.ptr, C.opus_int32(opusComplexity)); res != C.OPUS_OK {
		_ = enc.Close()
		return nil, fmt.Errorf("set opus complexity: %s (%d)", opusErrorString(res), int(res))
	}
	if res := C.opus_enc_set_max_bandwidth(enc.ptr, C.OPUS_BANDWIDTH_FULLBAND); res != C.OPUS_OK {
		_ = enc.Close()
		return nil, fmt.Errorf("set opus max bandwidth: %s (%d)", opusErrorString(res), int(res))
	}
	if res := C.opus_enc_set_signal(enc.ptr, C.OPUS_SIGNAL_MUSIC); res != C.OPUS_OK {
		_ = enc.Close()
		return nil, fmt.Errorf("set opus signal mode: %s (%d)", opusErrorString(res), int(res))
	}

	return enc, nil
}

func (e *cgoOpusEncoder) SetBitrate(bitrate int) error {
	if bitrate < MinOpusBitrate || bitrate > MaxOpusBitrate {
		return fmt.Errorf("opus bitrate %d out of range [%d, %d]", bitrate, MinOpusBitrate, MaxOpusBitrate)
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.ptr == nil {
		return errors.New("opus encoder closed")
	}
	if res := C.opus_enc_set_bitrate(e.ptr, C.opus_int32(bitrate)); res != C.OPUS_OK {
		return fmt.Errorf("set opus bitrate %d: %s (%d)", bitrate, opusErrorString(res), int(res))
	}
	e.bitrate = bitrate
	return nil
}

func (e *cgoOpusEncoder) Bitrate() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bitrate
}

func (e *cgoOpusEncoder) Encode(pcm []int16, data []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.ptr == nil {
		return 0, errors.New("opus encoder closed")
	}
	if len(pcm) == 0 {
		return 0, errors.New("opus: no PCM data supplied")
	}
	if len(data) == 0 {
		return 0, errors.New("opus: no output buffer supplied")
	}
	if len(pcm)%e.channels != 0 {
		return 0, fmt.Errorf("opus: PCM length %d is not a multiple of %d channels", len(pcm), e.channels)
	}

	frameSize := len(pcm) / e.channels
	n := C.opus_encode(
		e.ptr,
		(*C.opus_int16)(unsafe.Pointer(&pcm[0])),
		C.int(frameSize),
		(*C.uchar)(unsafe.Pointer(&data[0])),
		C.opus_int32(len(data)),
	)
	if n < 0 {
		return 0, fmt.Errorf("opus encode: %s (%d)", opusErrorString(C.int(n)), int(n))
	}
	return int(n), nil
}

func (e *cgoOpusEncoder) EncodeFloat32(pcm []float32, data []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.ptr == nil {
		return 0, errors.New("opus encoder closed")
	}
	if len(pcm) == 0 {
		return 0, errors.New("opus: no PCM data supplied")
	}
	if len(data) == 0 {
		return 0, errors.New("opus: no output buffer supplied")
	}
	if len(pcm)%e.channels != 0 {
		return 0, fmt.Errorf("opus: PCM length %d is not a multiple of %d channels", len(pcm), e.channels)
	}

	frameSize := len(pcm) / e.channels
	n := C.opus_encode_float(
		e.ptr,
		(*C.float)(unsafe.Pointer(&pcm[0])),
		C.int(frameSize),
		(*C.uchar)(unsafe.Pointer(&data[0])),
		C.opus_int32(len(data)),
	)
	if n < 0 {
		return 0, fmt.Errorf("opus encode float32: %s (%d)", opusErrorString(C.int(n)), int(n))
	}
	return int(n), nil
}

func (e *cgoOpusEncoder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.ptr != nil {
		C.opus_encoder_destroy(e.ptr)
		e.ptr = nil
		runtime.SetFinalizer(e, nil)
	}
	return nil
}
