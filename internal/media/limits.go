package media

import (
	"bytes"
	"image/gif"
	"image/jpeg"
	"image/png"

	"encoding/binary"
	"errors"
	"fmt"
	"github.com/disintegration/imaging"
	"golang.org/x/image/webp"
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
	// MaxDecodePixels is the largest canvas decoded: 25 Mpx, so that phone
	// photos (up to 5712 x 4284) are resized. Measured worst case at this
	// size: a 16-bit RGBA PNG, 290 MB peak in 1.2 s.
	MaxDecodePixels = 25_000_000
	// MaxHeavyJPEGPixels is the limit for a progressive or four-channel
	// (CMYK) JPEG, which keeps every coefficient in memory: measured 776 MB
	// peak at 25 Mpx, so about 520 MB here.
	MaxHeavyJPEGPixels = 16_777_216
	// MaxJPEGWork bounds scans times pixels (30 scans at 12 Mpx): each scan
	// is decoded over the whole picture again.
	MaxJPEGWork = 360_000_000
	// MaxDecodeSide: resizing builds a table for every pixel of the long
	// side (about 96 bytes each), so a 12,000,000 x 1 strip at the pixel
	// limit still took 1.16 GB.
	MaxDecodeSide = 16384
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
	// Only these four, decided from the bytes, before anything else. The
	// picture library also registers TIFF and BMP, and a tiled TIFF gets
	// round the size check.
	format := sniffFormat(src)
	if format == "" {
		return image.Config{}, "", fmt.Errorf("%w: decode image: not a jpeg, png, gif or webp picture", ErrImageTooLarge)
	}
	cfg, err := decodeConfigAs(format, src)
	if err != nil {
		return cfg, format, fmt.Errorf("decode image: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxDecodeSide || cfg.Height > MaxDecodeSide ||
		int64(cfg.Width)*int64(cfg.Height) > MaxDecodePixels {
		return cfg, format, fmt.Errorf("%w: %dx%d is over %d pixels", ErrImageTooLarge, cfg.Width, cfg.Height, MaxDecodePixels)
	}
	if format == "webp" {
		w, h, ok := webpFrameSize(src)
		if !ok || w <= 0 || h <= 0 || w > MaxDecodeSide || h > MaxDecodeSide || int64(w)*int64(h) > MaxDecodePixels {
			return cfg, format, fmt.Errorf("%w: webp frame %dx%d", ErrImageTooLarge, w, h)
		}
	}
	if format == "jpeg" {
		px := int64(cfg.Width) * int64(cfg.Height)
		n := jpegScans(src)
		if n > MaxJPEGScans || int64(n)*px > MaxJPEGWork {
			return cfg, format, fmt.Errorf("%w: %d scans over %d pixels", ErrImageTooLarge, n, px)
		}
		// A frame header that cannot be found (a stray byte between
		// segments) counts as heavy.
		if progressive, components := jpegFrame(src); (progressive || components != 3 && components != 1) && px > MaxHeavyJPEGPixels {
			return cfg, format, fmt.Errorf("%w: progressive or four-channel jpeg of %d pixels", ErrImageTooLarge, px)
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

// sniffFormat names the picture type from its first bytes, for the four
// types this server processes, or "" for anything else.
func sniffFormat(src []byte) string {
	switch {
	case len(src) >= 3 && src[0] == 0xFF && src[1] == 0xD8 && src[2] == 0xFF:
		return "jpeg"
	case len(src) >= 8 && string(src[:8]) == "\x89PNG\r\n\x1a\n":
		return "png"
	case len(src) >= 6 && (string(src[:6]) == "GIF87a" || string(src[:6]) == "GIF89a"):
		return "gif"
	case len(src) >= 12 && string(src[:4]) == "RIFF" && string(src[8:12]) == "WEBP":
		return "webp"
	}
	return ""
}

// decodeConfigAs and decodeAs call the decoder for exactly that format, never
// the general one that tries every registered format.
func decodeConfigAs(format string, src []byte) (image.Config, error) {
	r := bytes.NewReader(src)
	switch format {
	case "jpeg":
		return jpeg.DecodeConfig(r)
	case "png":
		return png.DecodeConfig(r)
	case "gif":
		return gif.DecodeConfig(r)
	case "webp":
		return webp.DecodeConfig(r)
	}
	return image.Config{}, fmt.Errorf("%w: unsupported format", ErrImageTooLarge)
}

func decodeAs(format string, src []byte) (image.Image, error) {
	r := bytes.NewReader(src)
	switch format {
	case "jpeg":
		img, err := jpeg.Decode(r)
		if err != nil {
			return nil, err
		}
		// Re-encoding drops EXIF, so apply its orientation to the pixels or
		// a portrait phone photo comes back sideways.
		return orient(img, jpegOrientation(src)), nil
	case "png":
		return png.Decode(r)
	case "gif":
		return gif.Decode(r) // first frame only
	case "webp":
		return webp.Decode(r)
	}
	return nil, fmt.Errorf("%w: unsupported format", ErrImageTooLarge)
}

// Reserve takes the decode slot ahead of fetching a stored file, so that
// requests waiting in the queue hold no memory. The caller passes
// SlotHeld in ProcessOptions and calls release when done.
func Reserve() (release func(), err error) {
	if decodeWaiting.Add(1) > maxDecodeWaiting+1 {
		decodeWaiting.Add(-1)
		return nil, ErrImageBusy
	}
	timer := time.NewTimer(decodeWait)
	defer timer.Stop()
	select {
	case decodeSlot <- struct{}{}:
		return func() { <-decodeSlot; decodeWaiting.Add(-1) }, nil
	case <-timer.C:
		decodeWaiting.Add(-1)
		return nil, ErrImageBusy
	}
}

// jpegOrientation reads the EXIF orientation (1 to 8) of a JPEG, or 1.
func jpegOrientation(src []byte) int {
	for i := 2; i+4 <= len(src) && src[i] == 0xFF; {
		marker, n := src[i+1], int(binary.BigEndian.Uint16(src[i+2:i+4]))
		if marker == 0xDA || n < 2 || i+2+n > len(src) {
			return 1
		}
		seg := src[i+4 : i+2+n]
		if marker == 0xE1 && len(seg) > 14 && string(seg[:6]) == "Exif\x00\x00" {
			return exifOrientation(seg[6:])
		}
		i += 2 + n
	}
	return 1
}

func exifOrientation(t []byte) int {
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	ifd := int(bo.Uint32(t[4:8]))
	if ifd+2 > len(t) {
		return 1
	}
	count := int(bo.Uint16(t[ifd : ifd+2]))
	for k := 0; k < count; k++ {
		e := ifd + 2 + 12*k
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:e+2]) == 0x0112 {
			if v := int(bo.Uint16(t[e+8 : e+10])); v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// orient turns the pixels the way the EXIF orientation says.
func orient(img image.Image, o int) image.Image {
	switch o {
	case 2:
		return imaging.FlipH(img)
	case 3:
		return imaging.Rotate180(img)
	case 4:
		return imaging.FlipV(img)
	case 5:
		return imaging.Transpose(img)
	case 6:
		return imaging.Rotate270(img)
	case 7:
		return imaging.Transverse(img)
	case 8:
		return imaging.Rotate90(img)
	}
	return img
}

// jpegFrame reads the start-of-frame segment: whether the JPEG is progressive
// and how many colour components it has.
func jpegFrame(src []byte) (progressive bool, components int) {
	for i := 2; i+4 <= len(src) && src[i] == 0xFF; {
		marker, n := src[i+1], int(binary.BigEndian.Uint16(src[i+2:i+4]))
		if n < 2 || i+2+n > len(src) {
			return false, 0
		}
		switch marker {
		case 0xC0, 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF:
			if n >= 8 {
				return marker == 0xC2 || marker == 0xC6 || marker == 0xCA || marker == 0xCE, int(src[i+9])
			}
			return false, 0
		case 0xDA:
			return false, 0
		}
		i += 2 + n
	}
	return false, 0
}
