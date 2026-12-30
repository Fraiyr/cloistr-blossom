package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// SVG is a document that can carry script, so no configuration may let the
// mirror serve it: listing it refuses to start.
func TestMirrorRefusesToStartWithNonRasterTypes(t *testing.T) {
	for _, mime := range []string{"image/svg+xml", "text/html", "application/octet-stream"} {
		cfg := core.DefaultMediaMirrorConfig()
		cfg.Enabled = true
		cfg.SigningKey = mirrorTestKey
		cfg.AllowedMimeTypes = append(cfg.AllowedMimeTypes, mime)
		if _, err := NewMediaMirrorService(nil, nil, cfg, nil); err == nil || !strings.Contains(err.Error(), mime) {
			t.Errorf("%s: err = %v, want a startup refusal naming it", mime, err)
		}
	}
}

// An SVG labelled as a PNG is refused from its bytes.
func TestMirrorRefusesSVGContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="8" height="8"><script>alert(1)</script></svg>`))
	}))
	defer srv.Close()

	svc, _ := newMirrorHarness(t, nil)
	_, err := svc.get(t, srv.URL+"/icon.png")
	assertMirrorError(t, err, core.MirrorStatusRefused, core.MirrorReasonTypeNotAllowed)
}

// The cap counts fetches that go out, across every caller; cache hits are
// free; a refusal for being busy is not remembered; the next minute works.
func TestMirrorCapsRemoteFetchesPerMinute(t *testing.T) {
	body := pngOfSize(t, 8, 8)
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Write(body)
	}))
	defer srv.Close()

	now := time.Unix(1_800_000_000, 0)
	svc, queries := newMirrorHarness(t, func(c *core.MediaMirrorConfig) { c.MaxFetchesPerMinute = 2 })
	svc.now = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		if _, err := svc.get(t, fmt.Sprintf("%s/%d.png", srv.URL, i)); err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
	}
	if _, err := svc.get(t, srv.URL+"/0.png"); err != nil {
		t.Fatalf("cache hit refused: %v", err)
	}

	_, err := svc.get(t, srv.URL+"/2.png")
	assertMirrorError(t, err, core.MirrorStatusUnreachable, core.MirrorReasonBusy)
	if n := fetches.Load(); n != 2 {
		t.Errorf("remote saw %d fetches, want 2", n)
	}
	if _, err := queries.GetMirroredMedia(context.Background(), urlHash(srv.URL+"/2.png")); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("busy refusal was recorded (err %v); it must not be cached", err)
	}

	now = now.Add(time.Minute)
	if _, err := svc.get(t, srv.URL+"/2.png"); err != nil {
		t.Errorf("next minute: %v", err)
	}
}

// Passing the cache cap evicts straight away, not at the next timed pass.
func TestMirrorEvictsAsSoonAsTheCapIsPassed(t *testing.T) {
	body := pngOfSize(t, 64, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()

	svc, queries := newMirrorHarness(t, func(c *core.MediaMirrorConfig) {
		c.CacheMaxBytes = int64(len(body))*3 + int64(len(body))/2
		c.EvictInterval = time.Hour
	})
	for i := 0; i < 8; i++ {
		if _, err := svc.get(t, fmt.Sprintf("%s/p%d.png", srv.URL, i)); err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
		total, err := queries.SumMirroredMediaSize(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if total > svc.config.CacheMaxBytes {
			t.Fatalf("after fetch %d the cache holds %d bytes, over the cap %d", i, total, svc.config.CacheMaxBytes)
		}
	}
}
