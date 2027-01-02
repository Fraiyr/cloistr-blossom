package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/png"
	"time"

	"github.com/disintegration/imaging"
	_ "golang.org/x/image/webp" // registers the WebP decoder for imaging.Decode

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// passThroughBytes is the largest animated image kept as it is. Animated
// emoji are small; anything bigger is shrunk to its first frame.
const passThroughBytes = 1 << 20

// resizeWait is how long a picture waits for a free resize slot before the
// request is answered "busy, try again" instead.
var resizeWait = 5 * time.Second

// shrink makes what the mirror stores and serves: every still picture is
// decoded (with its camera rotation applied), scaled down to fit ResizeTo
// pixels a side and written as PNG. Re-encoding is also what strips the
// metadata: location, camera, comments. Only a small animated image that
// already fits keeps its frames as they are, so that animated emoji keep
// moving, and its metadata is cut out (stripAnimated); a larger animated GIF
// becomes its first frame.
//
// Decoding runs in a pool of its own (resizeSlots), because a picture that
// passed every header check can still cost up to MaxPixels of memory to
// decode; without the pool a burst of them could fill the pod.
func (s *mediaMirrorService) shrink(ctx context.Context, data []byte, mime string) ([]byte, string, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", core.NewMirrorError(core.MirrorStatusRefused, core.MirrorReasonNotAnImage, err.Error())
	}
	if mime == "image/webp" && !animated(data) {
		// An extended WebP can state a 1 x 1 canvas around a huge frame, and
		// the decoder allocates for the frame.
		w, h, ok := webpFrameDims(data)
		if !ok || int64(w)*int64(h) > s.config.MaxPixels {
			return nil, "", core.NewMirrorError(core.MirrorStatusRefused, core.MirrorReasonTooManyPixels, fmt.Sprintf("webp frame %dx%d", w, h))
		}
	}
	if mime == "image/jpeg" && jpegScanCount(data) > maxMirrorJPEGScans {
		// Each scan is decoded again in full; hundreds keep the processor busy.
		return nil, "", core.NewMirrorError(core.MirrorStatusRefused, core.MirrorReasonTooManyPixels, "too many jpeg scans")
	}
	fits := cfg.Width <= s.config.ResizeTo && cfg.Height <= s.config.ResizeTo
	animated := isAnimated(data, mime)
	if animated && fits && len(data) <= passThroughBytes {
		clean, ok := stripAnimated(data, mime)
		if !ok {
			return nil, "", core.NewMirrorError(core.MirrorStatusRefused, core.MirrorReasonNotAnImage, "animated image with broken blocks")
		}
		return clean, mime, nil
	}
	if animated && mime == "image/webp" {
		// No decoder here reads animated WebP, so its first frame cannot be
		// taken out; refuse rather than serve something unchecked.
		return nil, "", core.NewMirrorError(core.MirrorStatusRefused, core.MirrorReasonTooLarge,
			fmt.Sprintf("animated webp %dx%d is larger than %d px or %d bytes", cfg.Width, cfg.Height, s.config.ResizeTo, passThroughBytes))
	}

	timer := time.NewTimer(resizeWait)
	defer timer.Stop()
	select {
	case s.resizeSlots <- struct{}{}:
		defer func() { <-s.resizeSlots }()
	case <-timer.C:
		return nil, "", core.NewMirrorError(core.MirrorStatusUnreachable, core.MirrorReasonBusy, "no free resize slot")
	case <-ctx.Done():
		return nil, "", core.NewMirrorError(core.MirrorStatusUnreachable, core.MirrorReasonBusy, ctx.Err().Error())
	}

	img, err := decodeSafely(data)
	if err != nil {
		return nil, "", core.NewMirrorError(core.MirrorStatusRefused, core.MirrorReasonNotAnImage, err.Error())
	}
	img = imaging.Fit(img, s.config.ResizeTo, s.config.ResizeTo, imaging.Lanczos)
	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&out, img); err != nil {
		return nil, "", core.NewMirrorError(core.MirrorStatusUnreachable, core.MirrorReasonStorage, err.Error())
	}
	return out.Bytes(), "image/png", nil
}

// decodePicture is the decoder, replaceable in tests. It reads only the first
// frame of a GIF.
var decodePicture = func(data []byte) (image.Image, error) {
	return imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
}

// decodeSafely turns a panic in a decoder into an error: the picture is refused
// like any other broken one, and remembered, so it is not tried again and again.
func decodeSafely(data []byte) (img image.Image, err error) {
	defer func() {
		if r := recover(); r != nil {
			img, err = nil, errors.New("the decoder panicked")
		}
	}()
	return decodePicture(data)
}

// isAnimated reports whether a GIF has more than one frame, or a WebP carries
// the animation flag. It reads headers and frame markers only, never pixels.
func isAnimated(data []byte, mime string) bool {
	switch mime {
	case "image/gif":
		return gifFrames(data) > 1
	case "image/webp":
		// RIFF....WEBPVP8X, then a flags byte whose bit 1 is "animation".
		return len(data) > 20 && string(data[12:16]) == "VP8X" && data[20]&0x02 != 0
	}
	return false
}

// gifFrames counts frames up to two without decoding any of them.
func gifFrames(data []byte) int {
	frames := 0
	_, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0
	}
	// Walk the block structure: header and logical screen, optional global
	// colour table, then extensions (0x21) and image descriptors (0x2C) until
	// the trailer (0x3B).
	if len(data) < 13 {
		return 0
	}
	i := 13
	if data[10]&0x80 != 0 {
		i += 3 << (uint(data[10]&0x07) + 1)
	}
	skipSubBlocks := func() bool {
		for i < len(data) {
			n := int(data[i])
			i++
			if n == 0 {
				return true
			}
			i += n
		}
		return false
	}
	for i < len(data) {
		switch data[i] {
		case 0x21: // extension: label, then sub-blocks
			i += 2
			if !skipSubBlocks() {
				return frames
			}
		case 0x2C: // image descriptor, optional local colour table, LZW size, data
			frames++
			if frames > 1 {
				return frames
			}
			if i+10 > len(data) {
				return frames
			}
			packed := data[i+9]
			i += 10
			if packed&0x80 != 0 {
				i += 3 << (uint(packed&0x07) + 1)
			}
			i++ // LZW minimum code size
			if !skipSubBlocks() {
				return frames
			}
		default: // 0x3B trailer, or garbage
			return frames
		}
	}
	return frames
}

// maxMirrorJPEGScans: an ordinary progressive JPEG has about 10 scans.
const maxMirrorJPEGScans = 30

// jpegScanCount counts start-of-scan markers (FF DA). In entropy-coded data a
// 0xFF byte is always followed by 0x00 or a restart marker, so FF DA appears
// only as a real marker.
func jpegScanCount(data []byte) int {
	n := 0
	for i := 0; i+1 < len(data); i++ {
		if data[i] == 0xFF && data[i+1] == 0xDA {
			if n++; n > maxMirrorJPEGScans {
				return n
			}
		}
	}
	return n
}

func animated(data []byte) bool { return isAnimated(data, "image/webp") }

// webpFrameDims reads the size of a WebP's first frame (VP8L or VP8 chunk).
func webpFrameDims(src []byte) (w, h int, ok bool) {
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
