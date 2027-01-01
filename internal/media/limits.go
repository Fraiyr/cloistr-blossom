package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"sync/atomic"
	"time"
)

// Limits on decoding a picture. Every caller of Process gets them: thumbnails
// (which need no sign-in), resized downloads and PUT /media. A small file can
// declare a huge canvas, and decoding it costs memory in proportion to the
// canvas, not the file; a JPEG can repeat its scans hundreds of times and keep
// the processor busy for each one. The header is read first and costs nothing.
const (
	// MaxDecodePixels is the largest canvas decoded (12 Mpx, about 100 MB at
	// 8 bytes a pixel). The pods have 1 GiB.
	MaxDecodePixels = 12_000_000
	// MaxProcessBytes: a stored file larger than this is never processed,
	// and callers refuse it from its recorded size before fetching it.
	MaxProcessBytes = 30 << 20
	// MaxJPEGScans: an ordinary progressive JPEG has about 10.
	MaxJPEGScans = 30
	// maxDecodeWaiting is how many requests may wait for the one decode slot;
	// the rest are told to try again at once.
	maxDecodeWaiting = 4
	// decodeBudget is the longest a request waits for the slot, and the
	// longest a decode may take before its result is thrown away.
	decodeBudget = 10 * time.Second
)

var (
	// ErrImageTooLarge: the picture is over a decode limit. The original
	// file is unaffected; only processing it is refused.
	ErrImageTooLarge = errors.New("picture too large to process")
	// ErrImageBusy: no decode slot came free in time. Try again shortly.
	ErrImageBusy = errors.New("picture processing busy, try again shortly")
)

// One decode at a time per process, with a short queue.
var (
	decodeSlot    = make(chan struct{}, 1)
	decodeWaiting atomic.Int32
	decodeWait    = decodeBudget // replaceable in tests
)

// checkDecodable refuses, from the header and the markers alone, a picture
// that would cost too much to decode.
func checkDecodable(src []byte) (image.Config, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(src))
	if err != nil {
		return cfg, format, fmt.Errorf("decode image: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > MaxDecodePixels {
		return cfg, format, fmt.Errorf("%w: %dx%d is over %d pixels", ErrImageTooLarge, cfg.Width, cfg.Height, MaxDecodePixels)
	}
	if format == "webp" {
		w, h, ok := webpFrameSize(src)
		if !ok || w <= 0 || h <= 0 || int64(w)*int64(h) > MaxDecodePixels {
			return cfg, format, fmt.Errorf("%w: webp frame %dx%d", ErrImageTooLarge, w, h)
		}
	}
	if format == "jpeg" {
		if n := jpegScans(src); n > MaxJPEGScans {
			return cfg, format, fmt.Errorf("%w: %d scans", ErrImageTooLarge, n)
		}
	}
	// GIF and WebP: the decoders used here read the first frame only (an
	// animated WebP is not decoded at all), so frames times pixels is one
	// frame's pixels, which the check above bounds.
	return cfg, format, nil
}

// jpegScans counts start-of-scan markers (FF DA). Inside entropy-coded data a
// 0xFF byte is always followed by 0x00 or a restart marker, so FF DA appears
// only as a real marker.
func jpegScans(src []byte) int {
	n := 0
	for i := 0; i+1 < len(src); i++ {
		if src[i] == 0xFF && src[i+1] == 0xDA {
			n++
			if n > MaxJPEGScans {
				return n
			}
		}
	}
	return n
}

// withDecodeSlot runs work in the single slot, or answers ErrImageBusy when
// the queue is full or the slot does not come free within the budget. Work
// that ran over the budget has its result thrown away.
func withDecodeSlot[T any](work func() (T, error)) (T, error) {
	var zero T
	if decodeWaiting.Add(1) > maxDecodeWaiting+1 {
		decodeWaiting.Add(-1)
		return zero, ErrImageBusy
	}
	timer := time.NewTimer(decodeWait)
	select {
	case decodeSlot <- struct{}{}:
		timer.Stop()
	case <-timer.C:
		decodeWaiting.Add(-1)
		return zero, ErrImageBusy
	}
	defer func() {
		<-decodeSlot
		decodeWaiting.Add(-1)
	}()
	start := time.Now()
	out, err := work()
	if err == nil && time.Since(start) > decodeBudget {
		return zero, fmt.Errorf("%w: processing took %v", ErrImageTooLarge, time.Since(start).Round(time.Second))
	}
	return out, err
}

// webpFrameSize reads the size of the first frame (VP8 or VP8L chunk) of a
// WebP. An extended WebP (VP8X) states a canvas size the decoder does not
// check against its frame, so the header alone can claim 1 x 1 around a huge
// frame.
func webpFrameSize(src []byte) (w, h int, ok bool) {
	if len(src) < 12 || string(src[:4]) != "RIFF" || string(src[8:12]) != "WEBP" {
		return 0, 0, false
	}
	for i := 12; i+8 <= len(src); {
		id, n := string(src[i:i+4]), int(binary.LittleEndian.Uint32(src[i+4:i+8]))
		d := src[i+8:]
		switch {
		case id == "VP8L" && len(d) >= 5 && d[0] == 0x2f:
			bits := binary.LittleEndian.Uint32(d[1:5])
			return int(bits&0x3FFF) + 1, int(bits>>14&0x3FFF) + 1, true
		case id == "VP8 " && len(d) >= 10:
			return int(binary.LittleEndian.Uint16(d[6:8]) & 0x3FFF), int(binary.LittleEndian.Uint16(d[8:10]) & 0x3FFF), true
		}
		if n < 0 || n > len(src) {
			return 0, 0, false
		}
		i += 8 + n + n%2
	}
	return 0, 0, false
}

// Sizes a picture may be resized to. A request is rounded up to the next one,
// so that the cache serves repeats and nobody can ask for thousands of
// variants of one file.
var allowedSizes = []int{32, 64, 96, 128, 150, 192, 256, 300, 384, 512, 600, 768, 1024, 1200, 1600, 2048}

// SnapSize rounds a requested width or height up to the next allowed size; 0
// stays 0 ("keep the aspect ratio").
func SnapSize(n int) int {
	if n <= 0 {
		return 0
	}
	for _, s := range allowedSizes {
		if n <= s {
			return s
		}
	}
	return allowedSizes[len(allowedSizes)-1]
}
