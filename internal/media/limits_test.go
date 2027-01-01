package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"runtime"
	"testing"
	"time"
)

// pngClaiming is a valid 1x1 PNG whose header claims w x h. Decoding it in
// full would allocate for the claimed canvas.
func pngClaiming(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	binary.BigEndian.PutUint32(b[16:], w)
	binary.BigEndian.PutUint32(b[20:], h)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	return b
}

func jpegWithScans(t *testing.T, extra int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	end := b[len(b)-2:]
	out := append([]byte{}, b[:len(b)-2]...)
	for i := 0; i < extra; i++ {
		out = append(out, 0xFF, 0xDA, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3F, 0x00)
	}
	return append(out, end...)
}

func TestProcessRefusesAHugeCanvasBeforeDecoding(t *testing.T) {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	start := time.Now()
	_, err := NewImageProcessor().Process(bytes.NewReader(pngClaiming(t, 20000, 20000)), ProcessOptions{Width: 150, Height: 150, Crop: true, Format: FormatJPEG})
	runtime.ReadMemStats(&b)
	if !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("err = %v, want ErrImageTooLarge", err)
	}
	if mb := (b.TotalAlloc - a.TotalAlloc) >> 20; mb > 10 || time.Since(start) > time.Second {
		t.Fatalf("refusal cost %d MB and %v", mb, time.Since(start))
	}
	if _, err := NewImageProcessor().Process(bytes.NewReader(pngClaiming(t, 5001, 5000)), ProcessOptions{Width: 150}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("just over 25 Mpx: %v", err)
	}
}

func TestProcessRefusesAJPEGWithTooManyScans(t *testing.T) {
	if _, err := NewImageProcessor().Process(bytes.NewReader(jpegWithScans(t, MaxJPEGScans)), ProcessOptions{Width: 64}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("err = %v, want ErrImageTooLarge", err)
	}
	if _, err := NewImageProcessor().Process(bytes.NewReader(jpegWithScans(t, 0)), ProcessOptions{Width: 64}); err != nil {
		t.Fatalf("an ordinary JPEG: %v", err)
	}
}

func TestProcessAnswersBusyWhenTheSlotIsTaken(t *testing.T) {
	old := decodeWait
	decodeWait = 50 * time.Millisecond
	t.Cleanup(func() { decodeWait = old })
	decodeSlot <- struct{}{}
	_, err := NewImageProcessor().Process(bytes.NewReader(jpegWithScans(t, 0)), ProcessOptions{Width: 64})
	<-decodeSlot
	if !errors.Is(err, ErrImageBusy) {
		t.Fatalf("err = %v, want ErrImageBusy", err)
	}
	if decodeWaiting.Load() != 0 {
		t.Fatalf("waiting count leaked: %d", decodeWaiting.Load())
	}
}

func TestProcessQueueIsShort(t *testing.T) {
	decodeWaiting.Add(maxDecodeWaiting + 1)
	t.Cleanup(func() { decodeWaiting.Add(-(maxDecodeWaiting + 1)) })
	start := time.Now()
	_, err := NewImageProcessor().Process(bytes.NewReader(jpegWithScans(t, 0)), ProcessOptions{Width: 64})
	if !errors.Is(err, ErrImageBusy) || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("a full queue must answer busy at once: %v after %v", err, time.Since(start))
	}
}

func TestSnapSizeRoundsUpToTheList(t *testing.T) {
	for in, want := range map[int]int{0: 0, 1: 32, 150: 150, 151: 192, 999: 1024, 1199: 1200, 5000: 2048} {
		if got := SnapSize(in); got != want {
			t.Errorf("SnapSize(%d) = %d, want %d", in, got, want)
		}
	}
}

func stripPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// allocatedMB runs f and reports the memory it allocated.
func allocatedMB(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return (b.TotalAlloc - a.TotalAlloc) >> 20
}

// cloistr-audit: a 107-byte PNG of 40,000 x 1 took 4.5 GB for a square
// thumbnail, because Fill scaled the short side up before cropping.
func TestProcessSquareThumbnailOfAStripIsCheap(t *testing.T) {
	for _, wh := range [][2]int{{MaxDecodeSide, 1}, {1, MaxDecodeSide}, {10000, 3}} {
		src := stripPNG(t, wh[0], wh[1])
		var res *ProcessResult
		var err error
		mb := allocatedMB(func() {
			res, err = NewImageProcessor().Process(bytes.NewReader(src), ProcessOptions{Width: 150, Height: 150, Crop: true, Format: FormatJPEG})
		})
		if err != nil {
			t.Fatalf("%dx%d: %v", wh[0], wh[1], err)
		}
		if res.Width != 150 || res.Height != 150 {
			t.Fatalf("%dx%d: got %dx%d", wh[0], wh[1], res.Width, res.Height)
		}
		if mb > 20 {
			t.Fatalf("%dx%d: allocated %d MB", wh[0], wh[1], mb)
		}
	}
}

func TestProcessCropKeepsTheCentre(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 300, 100))
	for x := 100; x < 200; x++ {
		for y := 0; y < 100; y++ {
			img.Set(x, y, color.RGBA{R: 255, A: 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	res, err := NewImageProcessor().Process(bytes.NewReader(b.Bytes()), ProcessOptions{Width: 50, Height: 50, Crop: true, Format: FormatPNG})
	if err != nil {
		t.Fatal(err)
	}
	out, err := png.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatal(err)
	}
	if r, _, _, _ := out.At(25, 25).RGBA(); r>>8 < 200 {
		t.Fatalf("centre is not the red middle third: r=%d", r>>8)
	}
}

// An extended WebP may state a 1 x 1 canvas around a huge frame; the frame's
// own size is what the decoder allocates for. (cloistr-audit's generator.)
func TestProcessReadsTheWebPFrameSizeNotTheCanvas(t *testing.T) {
	src := zzWebPFrame(16000, 16000)
	if _, _, err := checkDecodable(src); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("err = %v, want ErrImageTooLarge", err)
	}
	if _, _, err := checkDecodable(zzWebPFrame(100, 100)); err != nil {
		t.Fatalf("a small frame: %v", err)
	}
}

func TestProcessRefusesMoreThan30MB(t *testing.T) {
	big := append(stripPNG(t, 10, 10), make([]byte, MaxProcessBytes)...)
	if _, err := NewImageProcessor().Process(bytes.NewReader(big), ProcessOptions{Width: 64}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// VP8X canvas 1x1 around a lossless frame of w x h, every pixel one colour (0 bits each).
func zzWebPFrame(w, h int) []byte {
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

// cloistr-pr: a tiled TIFF got round the header check (127 KB, 514 MB). Only
// jpeg, png, gif and webp are processed, decided from the bytes.
func TestProcessOnlyTheFourFormats(t *testing.T) {
	for name, src := range map[string][]byte{
		"tiff": append([]byte("II*\x00\x08\x00\x00\x00"), make([]byte, 64)...),
		"bmp":  append([]byte("BM"), make([]byte, 64)...),
		"text": []byte("hello, this is not a picture"),
	} {
		if _, err := NewImageProcessor().Process(bytes.NewReader(src), ProcessOptions{Width: 64}); !errors.Is(err, ErrImageTooLarge) {
			t.Errorf("%s: err = %v, want refused", name, err)
		}
	}
	samples := map[string][]byte{"jpeg": jpegWithScans(t, 0), "png": stripPNG(t, 4, 4), "gif": []byte("GIF89a\x01\x00"), "webp": zzWebPFrame(4, 4)}
	for f, src := range samples {
		if got := sniffFormat(src); got != f {
			t.Errorf("%s recognised as %q", f, got)
		}
	}
}

// cloistr-audit: a 12,000,000 x 1 PNG sits at the pixel limit, and resizing
// builds a table for every pixel of its long side (1.16 GB for ?width=2048).
func TestProcessRefusesAVeryLongSide(t *testing.T) {
	for _, wh := range [][2]int{{12_000_000, 1}, {1, 12_000_000}, {MaxDecodeSide + 1, 1}} {
		src := stripPNG(t, wh[0], wh[1])
		for _, o := range []ProcessOptions{{Width: 2048}, {Height: 2048}, {Width: 150, Height: 150, Crop: true}} {
			var err error
			mb := allocatedMB(func() { _, err = NewImageProcessor().Process(bytes.NewReader(src), o) })
			if !errors.Is(err, ErrImageTooLarge) || mb > 40 {
				t.Fatalf("%dx%d %+v: err=%v, %d MB", wh[0], wh[1], o, err, mb)
			}
		}
	}
	if _, err := NewImageProcessor().Process(bytes.NewReader(stripPNG(t, MaxDecodeSide, 1)), ProcessOptions{Width: 150, Height: 150, Crop: true}); err != nil {
		t.Fatalf("exactly at the side limit: %v", err)
	}
}

// A portrait phone photo (EXIF orientation 6) comes back upright.
func TestProcessAppliesJPEGOrientation(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 40, 20)), nil); err != nil {
		t.Fatal(err)
	}
	// APP1 Exif, big-endian TIFF, one IFD entry: 0x0112 SHORT 1 = 6.
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := []byte{0xFF, 0xE1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}
	src := append(append(append([]byte{}, buf.Bytes()[:2]...), seg...), payload...)
	src = append(src, buf.Bytes()[2:]...)
	if jpegOrientation(src) != 6 {
		t.Fatalf("orientation %d, want 6", jpegOrientation(src))
	}
	res, err := NewImageProcessor().Process(bytes.NewReader(src), ProcessOptions{Format: FormatPNG})
	if err != nil {
		t.Fatal(err)
	}
	if res.Width != 20 || res.Height != 40 {
		t.Fatalf("got %dx%d, want 20x40 (turned upright)", res.Width, res.Height)
	}
}

func TestProcessNeverWritesGIF(t *testing.T) {
	res, err := NewImageProcessor().Process(bytes.NewReader(stripPNG(t, 8, 8)), ProcessOptions{Format: FormatGIF})
	if err != nil || res.Format != FormatPNG {
		t.Fatalf("got %v, %v", res, err)
	}
}

// Phone photos are resized: 5712 x 4284 (24.5 Mpx) passes the header check.
func TestPhonePhotoSizesPass(t *testing.T) {
	for _, wh := range [][2]uint32{{4032, 3024}, {5712, 4284}} {
		if _, _, err := checkDecodable(pngClaiming(t, wh[0], wh[1])); err != nil {
			t.Errorf("%dx%d: %v", wh[0], wh[1], err)
		}
	}
}

func TestJPEGFrameIsRead(t *testing.T) {
	if p, c := jpegFrame(jpegWithScans(t, 0)); p || c != 3 {
		t.Fatalf("baseline colour jpeg read as progressive=%v components=%d", p, c)
	}
}

// jpegClaiming rewrites a baseline JPEG's frame header: size, and SOF2
// (progressive) when asked. Enough for the header checks.
func jpegClaiming(t *testing.T, w, h uint16, progressive bool) []byte {
	t.Helper()
	src := jpegWithScans(t, 0)
	for i := 2; i+4 <= len(src); {
		n := int(binary.BigEndian.Uint16(src[i+2 : i+4]))
		if src[i+1] == 0xC0 {
			if progressive {
				src[i+1] = 0xC2
			}
			binary.BigEndian.PutUint16(src[i+5:], h)
			binary.BigEndian.PutUint16(src[i+7:], w)
			return src
		}
		i += 2 + n
	}
	t.Fatal("no frame header")
	return nil
}

// A progressive JPEG keeps every coefficient: measured 776 MB at 25 Mpx.
func TestProgressiveJPEGHasTheLowerLimit(t *testing.T) {
	if _, _, err := checkDecodable(jpegClaiming(t, 4200, 4200, true)); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("progressive 17.6 Mpx: %v", err)
	}
	if _, _, err := checkDecodable(jpegClaiming(t, 4200, 4200, false)); err != nil {
		t.Fatalf("baseline 17.6 Mpx: %v", err)
	}
	if _, _, err := checkDecodable(jpegClaiming(t, 4000, 4000, true)); err != nil {
		t.Fatalf("progressive 16 Mpx: %v", err)
	}
}

// A stray byte between two segments hides the frame header from the reader;
// a frame that was not found counts as heavy.
func TestJPEGWithoutAFoundFrameCountsAsHeavy(t *testing.T) {
	src := jpegClaiming(t, 4200, 4200, false)
	stray := append(append([]byte{}, src[:2]...), 0x00)
	stray = append(stray, src[2:]...)
	if p, c := jpegFrame(stray); p || c != 0 {
		t.Fatalf("frame found despite the stray byte: %v %d", p, c)
	}
	if _, _, err := checkDecodable(stray); err == nil {
		t.Fatal("17.6 Mpx JPEG with an unreadable frame header passed")
	}
}
