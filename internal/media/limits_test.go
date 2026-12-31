package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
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
	if _, err := NewImageProcessor().Process(bytes.NewReader(pngClaiming(t, 3000, 4001)), ProcessOptions{Width: 150}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("just over 12 Mpx: %v", err)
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
