package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// serveBytes is an origin that answers every request with body.
func serveBytes(t *testing.T, body []byte) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/pic"
}

func jpegOfSize(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x += 7 {
		img.Set(x, x%h, color.RGBA{R: 200, A: 255})
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// withExif puts an APP1 segment carrying marker right after the JPEG's SOI.
func withExif(jpg []byte, marker string) []byte {
	payload := append([]byte("Exif\x00\x00"), []byte(marker)...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	out := append([]byte{}, jpg[:2]...)
	out = append(out, seg...)
	out = append(out, payload...)
	return append(out, jpg[2:]...)
}

// withPNGText puts a tEXt chunk carrying marker right after the IHDR chunk.
func withPNGText(p []byte, marker string) []byte {
	data := append([]byte("Comment\x00"), []byte(marker)...)
	chunk := make([]byte, 4, 12+len(data))
	binary.BigEndian.PutUint32(chunk, uint32(len(data)))
	chunk = append(chunk, "tEXt"...)
	chunk = append(chunk, data...)
	crc := make([]byte, 4)
	binary.BigEndian.PutUint32(crc, crc32.ChecksumIEEE(append([]byte("tEXt"), data...)))
	chunk = append(chunk, crc...)
	at := 8 + 25 // signature, then IHDR (4 length + 4 type + 13 data + 4 crc)
	return append(append(append([]byte{}, p[:at]...), chunk...), p[at:]...)
}

func animatedGIF(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	anim := &gif.GIF{}
	for i := 0; i < frames; i++ {
		img := image.NewPaletted(image.Rect(0, 0, w, h), palette.Plan9)
		img.SetColorIndex(i%w, 0, uint8(i+1))
		anim.Image = append(anim.Image, img)
		anim.Delay = append(anim.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

// animatedWebPHeader is the start of an animated WebP: a VP8X chunk with the
// animation flag and the canvas size. Enough for the type and size checks.
func animatedWebPHeader(w, h int) []byte {
	vp8x := []byte{0x02, 0, 0, 0}
	for _, v := range []int{w - 1, h - 1} {
		vp8x = append(vp8x, byte(v), byte(v>>8), byte(v>>16))
	}
	body := append([]byte("WEBPVP8X\x0a\x00\x00\x00"), vp8x...)
	body = append(body, []byte("ANIM\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00")...)
	out := []byte("RIFF\x00\x00\x00\x00")
	binary.LittleEndian.PutUint32(out[4:], uint32(len(body)))
	return append(out, body...)
}

func decodedSize(t *testing.T, data []byte) (int, int, string) {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode served picture: %v", err)
	}
	return cfg.Width, cfg.Height, format
}

// A phone photo as a profile picture: shrunk to fit 256 px, stored as PNG.
func TestMirrorShrinksLargePicturesToFit(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	got, err := svc.get(t, serveBytes(t, jpegOfSize(t, 2000, 1000)))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	w, h, format := decodedSize(t, got.Data)
	if w != 256 || h != 128 || format != "png" || got.Mime != "image/png" {
		t.Fatalf("served %dx%d %s (%s), want 256x128 png", w, h, format, got.Mime)
	}
}

// Re-encoding is what strips metadata: location in a photo, comments in a PNG.
func TestMirrorStripsMetadata(t *testing.T) {
	for name, body := range map[string][]byte{
		"jpeg exif": withExif(jpegOfSize(t, 64, 64), "GPS-48.8584N-2.2945E"),
		"png text":  withPNGText(pngOfSize(t, 32, 32), "GPS-48.8584N-2.2945E"),
	} {
		svc, _ := newMirrorHarness(t, nil)
		got, err := svc.get(t, serveBytes(t, body))
		if err != nil {
			t.Fatalf("%s: get: %v", name, err)
		}
		if bytes.Contains(got.Data, []byte("GPS-48.8584N")) {
			t.Errorf("%s: metadata survived", name)
		}
		if w, h, _ := decodedSize(t, got.Data); w > 256 || h > 256 {
			t.Errorf("%s: %dx%d", name, w, h)
		}
	}
}

// Animated emoji keep moving: a small animated GIF is kept byte for byte.
func TestMirrorKeepsSmallAnimatedGIFs(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	body := animatedGIF(t, 32, 32, 3)
	got, err := svc.get(t, serveBytes(t, body))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !bytes.Equal(got.Data, body) || got.Mime != "image/gif" {
		t.Fatalf("small animated gif was changed (%d -> %d bytes, %s)", len(body), len(got.Data), got.Mime)
	}
}

func TestMirrorLargeAnimatedGIFBecomesItsFirstFrame(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	got, err := svc.get(t, serveBytes(t, animatedGIF(t, 600, 300, 2)))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if w, h, format := decodedSize(t, got.Data); w != 256 || h != 128 || format != "png" {
		t.Fatalf("served %dx%d %s, want 256x128 png", w, h, format)
	}
}

// No decoder here reads animated WebP, so a large one cannot be shrunk.
func TestMirrorRefusesLargeAnimatedWebP(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	_, err := svc.get(t, serveBytes(t, animatedWebPHeader(600, 600)))
	assertMirrorError(t, err, core.MirrorStatusRefused, core.MirrorReasonTooLarge)
}

func TestGifFramesCountsWithoutDecoding(t *testing.T) {
	for frames, want := range map[int]int{1: 1, 2: 2, 5: 2} {
		if got := gifFrames(animatedGIF(t, 16, 16, frames)); got != want {
			t.Errorf("%d frames: counted %d, want %d", frames, got, want)
		}
	}
}

// Decoding has a pool of its own: when it is full, the answer is "busy, try
// again", not a queue that grows with every request.
func TestMirrorResizePoolAnswersBusyWhenFull(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	old := resizeWait
	resizeWait = 50 * time.Millisecond
	t.Cleanup(func() { resizeWait = old })
	svc.resizeSlots <- struct{}{} // the only slot is taken
	_, _, err := svc.shrink(context.Background(), jpegOfSize(t, 800, 800), "image/jpeg")
	assertMirrorError(t, err, core.MirrorStatusUnreachable, core.MirrorReasonBusy)
	<-svc.resizeSlots
	if _, _, err := svc.shrink(context.Background(), jpegOfSize(t, 800, 800), "image/jpeg"); err != nil {
		t.Fatalf("with a free slot: %v", err)
	}
}

// One remote host gets at most its share of the minute; others still get theirs.
func TestMirrorCapsFetchesPerHost(t *testing.T) {
	svc, _ := newMirrorHarness(t, func(c *core.MediaMirrorConfig) {
		c.MaxFetchesPerMinute = 10
		c.MaxFetchesPerHostPerMinute = 2
	})
	now := time.Unix(1_800_000_000, 0)
	svc.now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if !svc.takeFetchBudget("a.example") {
			t.Fatalf("fetch %d to a.example refused", i+1)
		}
	}
	if svc.takeFetchBudget("a.example") {
		t.Fatal("third fetch to one host in a minute was allowed")
	}
	if !svc.takeFetchBudget("b.example") {
		t.Fatal("another host was refused")
	}
	now = now.Add(time.Minute)
	if !svc.takeFetchBudget("a.example") {
		t.Fatal("a new minute did not reset the host's share")
	}
}

func TestMirrorDefaultsFitProfilePictures(t *testing.T) {
	d := core.DefaultMediaMirrorConfig()
	if d.MaxObjectBytes != 5<<20 || d.MaxPixels != 12_000_000 || d.ResizeTo != 256 || d.MaxFetchesPerMinute != 300 || d.MaxFetchesPerHostPerMinute <= 0 || d.ResizeWorkers != 1 {
		t.Fatalf("defaults %+v", d)
	}
	_ = png.Encode
}

// A JPEG that repeats its scans keeps the processor busy for each one.
func TestMirrorRefusesAJPEGWithTooManyScans(t *testing.T) {
	jpg := jpegOfSize(t, 64, 64)
	bomb := append([]byte{}, jpg[:len(jpg)-2]...)
	for i := 0; i < 40; i++ {
		bomb = append(bomb, 0xFF, 0xDA, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3F, 0x00)
	}
	bomb = append(bomb, 0xFF, 0xD9)
	svc, _ := newMirrorHarness(t, nil)
	_, err := svc.get(t, serveBytes(t, bomb))
	assertMirrorError(t, err, core.MirrorStatusRefused, core.MirrorReasonTooManyPixels)
}

// VP8X canvas 1x1 around a lossless frame of w x h, every pixel one colour (0 bits each).
func webpFrameLie(w, h int) []byte {
	var acc uint64
	var n uint
	var vp []byte
	put := func(v uint64, k uint) {
		acc |= v << n
		n += k
		for n >= 8 {
			vp = append(vp, byte(acc))
			acc >>= 8
			n -= 8
		}
	}
	put(0x2f, 8)
	put(uint64(w-1), 14)
	put(uint64(h-1), 14)
	put(0, 1)
	put(0, 3)
	put(0, 1) // no transform
	put(0, 1) // no colour cache
	put(0, 1) // no meta huffman
	for i := 0; i < 5; i++ {
		put(1, 1)
		put(0, 1)
		put(0, 1)
		put(0, 1)
	}
	put(0, 32)
	put(0, 8)
	if len(vp)%2 == 1 {
		vp = append(vp, 0)
	}
	chunk := func(id string, d []byte) []byte {
		return append(binary.LittleEndian.AppendUint32([]byte(id), uint32(len(d))), d...)
	}
	body := append([]byte("WEBP"), chunk("VP8X", make([]byte, 10))...)
	body = append(body, chunk("VP8L", vp)...)
	return chunk("RIFF", body)
}

// An extended WebP stating a 1 x 1 canvas around a 16,000 x 16,000 frame.
func TestMirrorChecksTheWebPFrameNotTheCanvas(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	_, err := svc.get(t, serveBytes(t, webpFrameLie(16000, 16000)))
	assertMirrorError(t, err, core.MirrorStatusRefused, core.MirrorReasonTooManyPixels)
}
