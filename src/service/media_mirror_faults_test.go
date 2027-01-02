package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// No free resize slot says nothing about the picture: it is not remembered, and
// the next request succeeds.
func TestMirrorBusyIsNotRemembered(t *testing.T) {
	svc, queries := newMirrorHarness(t, nil)
	old := resizeWait
	resizeWait = 20 * time.Millisecond
	t.Cleanup(func() { resizeWait = old })
	link := serveBytes(t, jpegOfSize(t, 800, 800))

	svc.resizeSlots <- struct{}{}
	_, err := svc.get(t, link)
	assertMirrorError(t, err, core.MirrorStatusUnreachable, core.MirrorReasonBusy)
	<-svc.resizeSlots
	_, err = svc.get(t, link)
	require.NoError(t, err)
	n, err := queries.CountMirroredMedia(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

// failingSave is a store that fails, or panics, on the first save.
type failingSave struct {
	core.BlobStorage
	fail func()
	left int
}

func (f *failingSave) SaveWithDedup(ctx context.Context, pubkey, sha256, url string, size int64, mimeType string, blob []byte, created int64, mode core.EncryptionMode) (*core.Blob, bool, error) {
	if f.left > 0 {
		f.left--
		f.fail()
		return nil, false, errors.New("store down")
	}
	return f.BlobStorage.SaveWithDedup(ctx, pubkey, sha256, url, size, mimeType, blob, created, mode)
}

func TestMirrorOwnStorageFailureIsNotRemembered(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	svc.blobs = &failingSave{BlobStorage: svc.blobs, left: 1, fail: func() {}}
	link := serveBytes(t, pngOfSize(t, 20, 20))
	_, err := svc.get(t, link)
	assertMirrorError(t, err, core.MirrorStatusUnreachable, core.MirrorReasonStorage)
	_, err = svc.get(t, link)
	require.NoError(t, err)
}

// A picture that makes the decoder panic is refused, once and for all.
func TestMirrorDecoderPanicIsARefusal(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	calls := 0
	old := decodePicture
	decodePicture = func([]byte) (image.Image, error) { calls++; panic("index out of range") }
	t.Cleanup(func() { decodePicture = old })
	link := serveBytes(t, jpegOfSize(t, 800, 800))
	for i := 0; i < 2; i++ {
		_, err := svc.get(t, link)
		assertMirrorError(t, err, core.MirrorStatusRefused, core.MirrorReasonNotAnImage)
	}
	require.Equal(t, 1, calls)
}

// Should anything else panic, those waiting for the same address are let go and
// the address can be asked for again.
func TestMirrorPanicReleasesEverybodyWaiting(t *testing.T) {
	svc, _ := newMirrorHarness(t, nil)
	started, release := make(chan struct{}), make(chan struct{})
	svc.blobs = &failingSave{BlobStorage: svc.blobs, left: 1, fail: func() { close(started); <-release; panic("boom") }}
	link := serveBytes(t, pngOfSize(t, 20, 20))

	crashed := make(chan any, 1)
	go func() {
		defer func() { crashed <- recover() }()
		_, _ = svc.fetchOnce(context.Background(), "key", link)
	}()
	<-started
	waiter := make(chan error, 1)
	go func() {
		_, err := svc.fetchOnce(context.Background(), "key", link)
		waiter <- err
	}()
	time.Sleep(20 * time.Millisecond) // let it join the wait
	close(release)
	require.Equal(t, "boom", <-crashed)
	select {
	case err := <-waiter:
		if err != nil { // nil: it came after the crash and fetched by itself
			assertMirrorError(t, err, core.MirrorStatusUnreachable, core.MirrorReasonStorage)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after the work crashed")
	}
	_, err := svc.fetchOnce(context.Background(), "key", link)
	require.NoError(t, err)
}

// Many addresses that redirect to one host do not get around its share.
func TestMirrorCountsTheHostARedirectLeadsTo(t *testing.T) {
	svc, _ := newMirrorHarness(t, func(c *core.MediaMirrorConfig) { c.MaxFetchesPerHostPerMinute = 2 })
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(pngOfSize(t, 20, 20+hits))
	}))
	t.Cleanup(target.Close)
	u, err := url.Parse(target.URL)
	require.NoError(t, err)
	u.Host = "localhost:" + u.Port() // another host than the redirecting one
	var err3 error
	for i := 0; i < 3; i++ {
		redirecting := httptest.NewServer(http.RedirectHandler(u.String(), http.StatusFound))
		t.Cleanup(redirecting.Close)
		svc.hostCount["127.0.0.1"] = 0 // many different hosts, as far as the count goes
		_, err3 = svc.get(t, redirecting.URL+"/pic")
		if i < 2 {
			require.NoError(t, err3)
		}
	}
	assertMirrorError(t, err3, core.MirrorStatusUnreachable, core.MirrorReasonBusy)
	require.Equal(t, 2, hits)
}

const place = "GPS-48.8584N-2.2945E"

func TestMirrorStripsAnimatedGIFs(t *testing.T) {
	plain := animatedGIF(t, 32, 32, 3)
	at := 13 + 3<<(uint(plain[10]&0x07)+1)
	if plain[10]&0x80 == 0 {
		at = 13
	}
	block := func(label byte, parts ...string) []byte {
		b := []byte{0x21, label}
		for _, p := range parts {
			b = append(append(b, byte(len(p))), p...)
		}
		return append(b, 0)
	}
	dirty := bytes.Clone(plain[:at])
	dirty = append(dirty, block(0xFE, place)...)
	dirty = append(dirty, block(0xFF, "XMP DataXMP", place)...)
	dirty = append(dirty, block(0xFF, "NETSCAPE2.0", "\x01\x00\x00", place)...) // hidden behind a loop count
	dirty = append(dirty, plain[at:]...)
	dirty = append(dirty, place...) // after the end

	svc, _ := newMirrorHarness(t, nil)
	got, err := svc.get(t, serveBytes(t, dirty))
	require.NoError(t, err)
	require.Equal(t, "image/gif", got.Mime)
	require.NotContains(t, string(got.Data), place)
	require.Equal(t, plain, got.Data, "the picture itself is unchanged")
	all, err := gif.DecodeAll(bytes.NewReader(got.Data))
	require.NoError(t, err)
	require.Len(t, all.Image, 3)
}

func TestMirrorStripsAnimatedWebP(t *testing.T) {
	chunk := func(id, body string) string {
		return string(appendWebPChunk(nil, id, []byte(body)))
	}
	file := func(flags byte, chunks ...string) []byte {
		body := "WEBP" + chunk("VP8X", string([]byte{flags, 0, 0, 0, 31, 0, 0, 31, 0, 0})) + strings.Join(chunks, "")
		return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
	}
	anim, head := chunk("ANIM", "\x00\x00\x00\x00\x00\x00"), strings.Repeat("\x00", 16)
	dirty := file(0x02|0x20|0x08|0x04, chunk("ICCP", place), anim,
		chunk("ANMF", head+chunk("VP8L", "abc")+chunk("NOTE", place)), chunk("EXIF", place), chunk("XMP ", place), chunk("WHAT", place))
	got, ok := stripAnimated(append(dirty, place...), "image/webp")
	require.True(t, ok)
	require.Equal(t, file(0x02, anim, chunk("ANMF", head+chunk("VP8L", "abc"))), got)

	again, ok := stripAnimated(got, "image/webp")
	require.True(t, ok)
	require.Equal(t, got, again)
}

// Cut off anywhere, or with any byte changed, it says no or returns something;
// it never reads outside the data.
func TestStripAnimatedSurvivesBrokenFiles(t *testing.T) {
	whole := animatedGIF(t, 8, 8, 2)
	webp := append(animatedWebPHeader(8, 8), appendWebPChunk(nil, "ANMF", append(make([]byte, 16), appendWebPChunk(nil, "VP8L", []byte("abc"))...))...)
	binary.LittleEndian.PutUint32(webp[4:], uint32(len(webp)-8))
	for mime, data := range map[string][]byte{"image/gif": whole, "image/webp": webp} {
		for i := range data {
			if _, ok := stripAnimated(data[:i], mime); ok {
				t.Errorf("%s cut at %d was accepted", mime, i)
			}
			for _, v := range []byte{0x00, 0x7F, 0xFF} {
				changed := bytes.Clone(data)
				changed[i] = v
				stripAnimated(changed, mime)
			}
		}
	}
}
